// Package trackinghealth checks what a project's events carry for problems that
// make its numbers wrong or keep data it should not: docs/architecture/tracking-health.md.
package trackinghealth

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// window is how far back a check looks, before the request.
	window = 30 * 24 * time.Hour
	// maxRows is the most versions or places a check returns.
	maxRows = 20
	// firstFixedBrowserVersion is the first pug-web release that sends $platform.
	firstFixedBrowserVersion = "0.0.4"
	// maxVersionRunes is the longest $sdkVersion a check returns; a client sends it.
	maxVersionRunes = 64
	// maxNameRunes is the longest property name a check returns.
	maxNameRunes = 128
	// peopleAddresses is how many distinct addresses one place must hold for
	// them to be people's: one is often the site's own, as in a contact link.
	peopleAddresses = 2
	// aheadBy is how much later than its arrival an event must be dated to count
	// as ahead.
	aheadBy = 5 * time.Minute
	// dayMinEvents is the fewest events a day needs for its share ahead to count.
	dayMinEvents = 100
	// dayShareAhead is the share of a day's events ahead that makes the check WARN.
	dayShareAhead = 0.05
	// readMaxMemory is the max_memory_usage, in bytes, of each read.
	readMaxMemory = 2 << 30
)

// Project is what the checks need of a project.
type Project struct {
	ID         string
	CreateTime time.Time
	// Timezone is the project's reporting zone, which days are counted in.
	Timezone string
}

// Service runs the checks.
type Service struct {
	ch *chdb.Conn
}

// NewService returns a Service reading ClickHouse through ch.
func NewService(ch *chdb.Conn) *Service {
	if ch == nil {
		panic("trackinghealth: ClickHouse is nil")
	}
	return &Service{ch: ch}
}

// Check runs every check over the window before now, and logs and records an
// error it returns.
func (s *Service) Check(ctx context.Context, p Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error) {
	resp, err := s.check(ctx, p, now)
	if err != nil {
		slog.ErrorContext(ctx, "check a project's tracking health", slog.String("project_id", p.ID), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	return resp, nil
}

func (s *Service) check(ctx context.Context, p Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error) {
	loc, err := tzx.Load(p.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load the project's timezone: %w", err)
	}
	end := now.UTC().Truncate(time.Millisecond)
	start := end.Add(-window)
	r := reader{ch: s.ch}
	versions, total, err := r.oldBrowserSDK(ctx, p.ID, start, end)
	if err != nil {
		return nil, err
	}
	addresses, err := r.emailAddresses(ctx, p.ID, start, end)
	if err != nil {
		return nil, err
	}
	days, err := r.clocksAhead(ctx, p.ID, start, end, loc)
	if err != nil {
		return nil, err
	}
	before, err := r.beforeProject(ctx, p.ID, p.CreateTime)
	if err != nil {
		return nil, err
	}
	return healthv1.GetTrackingHealthResponse_builder{
		StartTime: timestamppb.New(start),
		EndTime:   timestamppb.New(end),
		Checks: []*healthv1.TrackingCheck{
			oldBrowserSDKCheck(versions, total),
			emailAddressCheck(addresses),
			clocksAheadCheck(days),
			beforeProjectCheck(before, p.CreateTime),
		},
	}.Build(), nil
}

// found is how many events a read found, and the times of the earliest and the
// latest of them.
type found struct {
	events      int64
	first, last time.Time
}

// set gives c found's counts, and its times when it found any.
func (f found) set(c *healthv1.TrackingCheck) {
	c.SetEventCount(f.events)
	if f.events > 0 {
		c.SetFirstSeenTime(timestamppb.New(f.first))
		c.SetLastSeenTime(timestamppb.New(f.last))
	}
}

// versionCount is the events of one $sdkVersion.
type versionCount struct {
	version string
	found
}

// oldBrowserSDKCheck judges the web events without $platform: total over every
// version, and the versions with the most events, at most maxRows.
func oldBrowserSDKCheck(versions []versionCount, total found) *healthv1.TrackingCheck {
	details := healthv1.OldBrowserSdkDetails_builder{FirstFixedVersion: proto.String(firstFixedBrowserVersion)}.Build()
	for _, v := range versions[:min(len(versions), maxRows)] {
		details.SetVersions(append(details.GetVersions(), healthv1.SdkVersionCount_builder{
			Version:    proto.String(cleanText(v.version, maxVersionRunes)),
			EventCount: proto.Int64(v.events),
		}.Build()))
	}
	c := healthv1.TrackingCheck_builder{
		Kind:          healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK.Enum(),
		State:         healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK.Enum(),
		OldBrowserSdk: details,
	}.Build()
	if total.events > 0 {
		c.SetState(healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN)
	}
	total.set(c)
	return c
}

// cleanText readies a value a client sent, a $sdkVersion or a property's name,
// for a response: valid UTF-8, no control characters, at most maxRunes.
func cleanText(v string, maxRunes int) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(v, "\uFFFD"))
	if utf8.RuneCountInString(v) > maxRunes {
		v = string([]rune(v)[:maxRunes])
	}
	return v
}

// addressPlace is one place that held email addresses.
type addressPlace struct {
	kind         healthv1.EmailAddressPlaceKind
	propertyName string
	addresses    int64
	found
}

// addressReads is what the email read found: the places that held the most
// events with an address, at most maxRows, every event that held one anywhere,
// and the most distinct addresses one place held, over every place.
type addressReads struct {
	places []addressPlace
	all    found
	most   int64
}

// emailAddressCheck judges the places that held addresses.
func emailAddressCheck(a addressReads) *healthv1.TrackingCheck {
	details := healthv1.EmailAddressDetails_builder{}.Build()
	for _, p := range a.places[:min(len(a.places), maxRows)] {
		place := healthv1.EmailAddressPlace_builder{
			Kind:         p.kind.Enum(),
			EventCount:   proto.Int64(p.events),
			AddressCount: proto.Int64(p.addresses),
		}.Build()
		if p.kind == healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY {
			place.SetName(cleanText(p.propertyName, maxNameRunes))
		}
		details.SetPlaces(append(details.GetPlaces(), place))
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	switch {
	case a.most >= peopleAddresses:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
	case a.most > 0:
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	c := healthv1.TrackingCheck_builder{
		Kind:           healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES.Enum(),
		State:          state.Enum(),
		EmailAddresses: details,
	}.Build()
	a.all.set(c)
	return c
}

// day is one of the project's days of the window, and its events.
type day struct {
	start         time.Time
	events, ahead int64
}

// aheadReads is what the clocks read found: each day of the window, the events
// ahead, and those of them dated after the window's end.
type aheadReads struct {
	days   []day
	ahead  found
	future int64
}

// clocksAheadCheck judges the events dated later than they arrived.
func clocksAheadCheck(r aheadReads) *healthv1.TrackingCheck {
	details := healthv1.ClocksAheadDetails_builder{FutureEventCount: proto.Int64(r.future)}.Build()
	var checked int64
	worst := -1
	for i, d := range r.days {
		checked += d.events
		if d.events < dayMinEvents || d.ahead == 0 {
			continue
		}
		if worst < 0 || share(d) > share(r.days[worst]) {
			worst = i
		}
	}
	details.SetCheckedEventCount(checked)
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if r.ahead.events > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	if worst >= 0 {
		details.SetWorstDayStartTime(timestamppb.New(r.days[worst].start))
		details.SetWorstDayShare(share(r.days[worst]))
		if share(r.days[worst]) >= dayShareAhead {
			state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
		}
	}
	c := healthv1.TrackingCheck_builder{
		Kind:        healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD.Enum(),
		State:       state.Enum(),
		ClocksAhead: details,
	}.Build()
	r.ahead.set(c)
	return c
}

// share is the share of d's events that were ahead.
func share(d day) float64 { return float64(d.ahead) / float64(d.events) }

// beforeProjectCheck judges the events dated before the project was created.
func beforeProjectCheck(before found, created time.Time) *healthv1.TrackingCheck {
	c := healthv1.TrackingCheck_builder{
		Kind:  healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_BEFORE_PROJECT.Enum(),
		State: healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK.Enum(),
		BeforeProject: healthv1.BeforeProjectDetails_builder{
			ProjectCreateTime: timestamppb.New(created),
		}.Build(),
	}.Build()
	if before.events > 0 {
		c.SetState(healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO)
	}
	before.set(c)
	return c
}
