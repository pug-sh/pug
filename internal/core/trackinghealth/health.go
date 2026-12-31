// Package trackinghealth checks what a project's events carry for problems that
// make its numbers wrong or keep data it should not: docs/architecture/tracking-health.md.
package trackinghealth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// window is how far back a check looks, before the request, unless its kind
	// says otherwise.
	window = 30 * 24 * time.Hour
	// checkTimeout is the longest one check may take. A slower one answers
	// UNKNOWN, and the others still run, all with time to spare in the minute a
	// client waits.
	checkTimeout = 8 * time.Second
	// readMaxMemory is the max_memory_usage, in bytes, of each check's read.
	readMaxMemory = 2 << 30

	// firstFixedBrowserVersion is the first pug-web release that sends $platform.
	firstFixedBrowserVersion = "0.0.4"

	// maxPlaces is the most places the email check returns.
	maxPlaces = 20
	// maxNameRunes is the longest property name a check returns.
	maxNameRunes = 128
	// peopleAddresses is how many distinct addresses that aren't the site's own
	// one place must hold to be taken for people's: one is often a contact link's.
	peopleAddresses = 2

	// aheadBy is how much later than its arrival an event must be dated to count
	// as ahead.
	aheadBy = 5 * time.Minute
	// dayMinEvents is the fewest events a day needs for its share ahead to be
	// judged.
	dayMinEvents = 100
	// dayMinVisitors is the fewest visitors with an event ahead a day needs to be
	// judged: fewer are their own devices' clocks, which a site can't fix.
	dayMinVisitors = 3
	// dayShareAhead is the share of a judged day's events ahead that makes the
	// check WARN.
	dayShareAhead = 0.05
)

// browserVersionsWithoutPlatform are the pug-web releases before
// firstFixedBrowserVersion.
var browserVersionsWithoutPlatform = []string{"0.0.1", "0.0.2", "0.0.3"}

// Project is what the checks need of a project.
type Project struct {
	ID         string
	CreateTime time.Time
	// Timezone is the project's reporting zone, which days are counted in.
	Timezone string
}

// Service runs the checks.
type Service struct {
	ch       *chdb.Conn
	releases releaseReader // nil on a server that names no new versions
	running  sync.Map      // each project's *sharedRun, by the project's id
}

// sharedRun is a run of a project's checks that other requests may wait for. Its
// answer is set once done is closed.
type sharedRun struct {
	zone     string // the reporting zone it counts days in
	done     chan struct{}
	answered bool // false when its request ended first, or a check panicked
	resp     *healthv1.GetTrackingHealthResponse
	err      error
}

// NewService returns a Service reading ClickHouse through ch. The version that
// went out before an event stopped comes from reader, which is nil on a server
// that names none.
func NewService(ch *chdb.Conn, reader *releases.Service) *Service {
	if ch == nil {
		panic("trackinghealth: ClickHouse is nil")
	}
	s := &Service{ch: ch}
	if reader != nil { // a nil *releases.Service in the interface wouldn't be nil
		s.releases = reader
	}
	return s
}

// Check runs every check over the window before now. One that fails answers
// UNKNOWN; Check returns an error only when every one failed or ctx ended. It
// logs and records each failure. A project's checks run once at a time: whoever
// asks for them in the same zone meanwhile gets the same answer, so nobody may
// change it.
func (s *Service) Check(ctx context.Context, p Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error) {
	own := &sharedRun{zone: p.Timezone, done: make(chan struct{})}
	for {
		v, running := s.running.LoadOrStore(p.ID, own)
		if !running {
			// Deferred, since a panic in a check is recovered from further up. The others then start again.
			defer close(own.done)
			defer s.running.Delete(p.ID)
			own.resp, own.err = s.check(ctx, p, now)
			own.answered = own.err == nil || ctx.Err() == nil
			return own.resp, own.err
		}
		other := v.(*sharedRun)
		select {
		case <-other.done:
		case <-ctx.Done():
			err := fmt.Errorf("wait for the project's running checks: %w", ctx.Err())
			slog.ErrorContext(ctx, "wait for a tracking health run", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		if other.answered && other.zone == p.Timezone {
			return other.resp, other.err
		}
	}
}

func (s *Service) check(ctx context.Context, p Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error) {
	to := now.Truncate(time.Millisecond)
	r := reader{ch: s.ch, releases: s.releases, project: p, from: to.Add(-window), to: to}
	checks, err := runChecks(ctx, []check{
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK, r.oldBrowserSDK},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES, r.emailAddresses},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD, r.clocksAhead},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_BEFORE_PROJECT, r.beforeProject},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_STOPPED_EVENTS, r.stoppedEvents},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_NONSTANDARD_NAMES, r.nonstandardNames},
		{healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_REPEATED_PAGE_VIEWS, r.repeatedPageViews},
	})
	if err != nil {
		return nil, err
	}
	return healthv1.GetTrackingHealthResponse_builder{
		StartTime: timestamppb.New(r.from),
		EndTime:   timestamppb.New(r.to),
		Checks:    checks,
	}.Build(), nil
}

// check is one of the checks. What run returns has no kind yet.
type check struct {
	kind healthv1.TrackingCheckKind
	run  func(context.Context) (*healthv1.TrackingCheck, error)
}

// errRecorded marks a check's failure that was logged and recorded where it
// happened.
var errRecorded = errors.New("recorded where it happened")

// runChecks runs each check in turn, so that one that fails costs only its own
// answer. It logs and records each failure that isn't errRecorded.
func runChecks(ctx context.Context, checks []check) ([]*healthv1.TrackingCheck, error) {
	out := make([]*healthv1.TrackingCheck, 0, len(checks))
	var failed []error
	for _, c := range checks {
		answer, err := c.answer(ctx)
		if err != nil {
			err = fmt.Errorf("%v: %w", c.kind, err)
			if !errors.Is(err, errRecorded) {
				slog.ErrorContext(ctx, "run a tracking health check", slogx.Error(err))
				telemetry.RecordError(ctx, err)
			}
			if ctx.Err() != nil {
				return nil, err
			}
			failed = append(failed, err)
			answer = healthv1.TrackingCheck_builder{
				State: healthv1.TrackingCheckState_TRACKING_CHECK_STATE_UNKNOWN.Enum(),
			}.Build()
		}
		answer.SetKind(c.kind)
		out = append(out, answer)
	}
	if len(failed) == len(checks) {
		return nil, errors.Join(failed...)
	}
	return out, nil
}

// answer runs c for at most checkTimeout.
func (c check) answer(ctx context.Context) (*healthv1.TrackingCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return c.run(ctx)
}

// found is how many events a read found, and when the earliest and the latest
// of them were dated.
type found struct {
	events      int64
	first, last time.Time
}

// add counts o's events in f.
func (f *found) add(o found) {
	if o.events == 0 {
		return
	}
	if f.events == 0 || o.first.Before(f.first) {
		f.first = o.first
	}
	if o.last.After(f.last) {
		f.last = o.last
	}
	f.events += o.events
}

// set gives c the count in f, and its times when it found any.
func (f *found) set(c *healthv1.TrackingCheck) {
	c.SetEventCount(f.events)
	if f.events > 0 {
		c.SetOldestEventTime(timestamppb.New(f.first))
		c.SetNewestEventTime(timestamppb.New(f.last))
	}
}

// versionCount is the web events of one pug-web release.
type versionCount struct {
	version string
	found
}

// oldBrowserSDKCheck judges the web events of the releases without $platform.
func oldBrowserSDKCheck(versions []versionCount) *healthv1.TrackingCheck {
	details := healthv1.OldBrowserSdkDetails_builder{FirstFixedVersion: proto.String(firstFixedBrowserVersion)}.Build()
	var all found
	for _, v := range versions {
		all.add(v.found)
		details.SetVersions(append(details.GetVersions(), healthv1.SdkVersionCount_builder{
			Version:    proto.String(v.version),
			EventCount: proto.Int64(v.events),
		}.Build()))
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if all.events > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
	}
	c := healthv1.TrackingCheck_builder{State: state.Enum(), OldBrowserSdk: details}.Build()
	all.set(c)
	return c
}

// addressPlace is one place that held email addresses.
type addressPlace struct {
	kind              healthv1.EmailAddressPlaceKind
	propertyName      string
	events, addresses int64
	// external is how many of the addresses were on an event whose page is at
	// another domain, or that has no page, and lastExternal when the latest such
	// event was dated.
	external     int64
	lastExternal time.Time
}

// emailAddressCheck judges the places that held addresses, and all, the events
// that held one anywhere. A place with peopleAddresses external ones is among
// places if any has them.
func emailAddressCheck(places []addressPlace, all found) *healthv1.TrackingCheck {
	details := healthv1.EmailAddressDetails_builder{}.Build()
	var most int64
	for _, p := range places {
		most = max(most, p.external)
		place := healthv1.EmailAddressPlace_builder{
			Kind:                 p.kind.Enum(),
			EventCount:           proto.Int64(p.events),
			AddressCount:         proto.Int64(p.addresses),
			ExternalAddressCount: proto.Int64(p.external),
		}.Build()
		if p.kind == healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY {
			place.SetName(cleanName(p.propertyName))
		}
		if p.external > 0 {
			place.SetNewestExternalAddressTime(timestamppb.New(p.lastExternal))
		}
		details.SetPlaces(append(details.GetPlaces(), place))
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	switch {
	case most >= peopleAddresses:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
	case len(places) > 0:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	c := healthv1.TrackingCheck_builder{State: state.Enum(), EmailAddresses: details}.Build()
	all.set(c)
	return c
}

// addressInName matches an email address in a property's name, encoded or not,
// and whatever touches it: losing some of a name is better than returning an
// address.
var addressInName = regexp.MustCompile(`[^\s@]+(@|%40)[^\s@]+\.[^\s@]+`)

// cleanName readies a property's name, which a client sent, for a response:
// valid UTF-8, no control characters, "[email]" for an address, at most
// maxNameRunes. The control characters go first, since dropping one can make an
// address, and the cut comes last, since it could leave part of one.
func cleanName(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(v, "\uFFFD"))
	v = addressInName.ReplaceAllLiteralString(v, "[email]")
	if utf8.RuneCountInString(v) > maxNameRunes {
		v = string([]rune(v)[:maxNameRunes])
	}
	return v
}

// day is one of the project's days, and its events in the window.
type day struct {
	start         time.Time
	events, ahead int64
	// visitorsAhead is how many visitors sent the events ahead.
	visitorsAhead int64
}

// aheadReads is what the clocks read found: the days, every event ahead, and
// how many of those are dated after the window.
type aheadReads struct {
	days   []day
	ahead  found
	future int64
}

// clocksAheadCheck judges the events dated later than they arrived, in a
// window that starts at from.
func clocksAheadCheck(r aheadReads, from time.Time) *healthv1.TrackingCheck {
	var checked int64
	var worst time.Time
	var worstShare float64
	for _, d := range r.days {
		checked += d.events
		// The window holds only the end of a day that starts before it.
		if d.start.Before(from) || d.events < dayMinEvents || d.visitorsAhead < dayMinVisitors {
			continue
		}
		if share := float64(d.ahead) / float64(d.events); share > worstShare {
			worst, worstShare = d.start, share
		}
	}
	details := healthv1.ClocksAheadDetails_builder{
		CheckedEventCount: proto.Int64(checked),
		FutureEventCount:  proto.Int64(r.future),
	}.Build()
	if worstShare > 0 {
		details.SetWorstDayStartTime(timestamppb.New(worst))
		details.SetWorstDayShare(worstShare)
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	switch {
	case worstShare >= dayShareAhead:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
	case r.ahead.events > 0:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	c := healthv1.TrackingCheck_builder{State: state.Enum(), ClocksAhead: details}.Build()
	r.ahead.set(c)
	return c
}

// beforeProjectCheck judges the events dated before the project was created.
func beforeProjectCheck(before found, created time.Time) *healthv1.TrackingCheck {
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if before.events > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	c := healthv1.TrackingCheck_builder{
		State: state.Enum(),
		BeforeProject: healthv1.BeforeProjectDetails_builder{
			ProjectCreateTime: timestamppb.New(created),
		}.Build(),
	}.Build()
	before.set(c)
	return c
}
