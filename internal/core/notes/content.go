package notes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

const (
	// contentMinVisitors is the fewest visitors that new content must draw on
	// one of the project's days: the bar a client value passes before a note
	// prints it.
	contentMinVisitors = valueMinVisitors
	// contentShare is the part of a usual day's visitors that it must draw too:
	// one in contentShare. An app can have dozens of new titles a day.
	contentShare = 4
	// contentUsualDays is the days before the one judged whose upper median is a
	// usual day of the app.
	contentUsualDays = 14
	// contentWindowDays is the days content is new for, counting the day it was
	// first opened.
	contentWindowDays = 7
	// contentScreenDays is how far back from those days a pass first looks for
	// content's earlier events, and where it counts the days with an id.
	contentScreenDays = 28
	// contentMinDays is on how many of the contentScreenDays somebody must have
	// opened content with an id: all of an app's content looks new in the first
	// weeks after it began to send ids.
	contentMinDays = 14
	// contentHistoryDays is how far back a pass looks for earlier events at most.
	contentHistoryDays = 90
)

// contentEmoji is a sign that says NEW.
var contentEmoji = string(rune(0x1F195))

// contentKey is the group key of a content launch note: "content:" and the
// first 32 hex digits of the id's sha256. It leaves out the id's property, since
// an app can send the same id in another one the next day.
func contentKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "content:" + hex.EncodeToString(sum[:16])
}

// contentLaunches runs the content_launch source: it notes new content that drew
// many of an app's visitors on one of the project's days, one piece a day at
// most, and extends the note on each later day of its first contentWindowDays
// that draws enough. A read or a note that fails doesn't stop the rest. The
// pass's deadline does, since every read after it would fail too.
func (s *Service) contentLaunches(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r := reader{ch: s.ch, now: now}
	for _, z := range byZone(projects) {
		if ctx.Err() != nil {
			break
		}
		if err := s.contentInZone(ctx, r, z, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(cutShort(ctx, "the content launches", errs)...)
}

// contentInZone judges one zone's projects whose apps name content, each on two
// days: yesterday, up to its end, then today. Yesterday's last pass ran before
// that day's last visitors came, so today's count them.
func (s *Service) contentInZone(ctx context.Context, r reader, z zoneProjects, now time.Time, res *Result) error {
	zone := slog.String("time_zone", z.loc.String())
	starts := dayStarts(z.loc, now, contentUsualDays+2)
	ids, err := r.contentProjects(ctx, z.ids, starts[contentUsualDays])
	if err != nil {
		return failed(ctx, "read which projects name content", err, zone)
	}
	if len(ids) == 0 {
		return nil
	}
	counts, err := r.appVisitors(ctx, ids, starts, now)
	if err != nil {
		return failed(ctx, "read the apps' visitors", err, zone)
	}
	notes, err := s.notes.LivePugNotesByKey(ctx, annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH, ids, time.Time{})
	if err != nil {
		return failed(ctx, "look up the content launch notes", err, zone)
	}
	var errs []error
	for _, id := range z.ids {
		visitors := counts[id].visitors
		if len(visitors) == 0 {
			continue
		}
		p := Project{ID: id, Loc: z.loc, Created: z.created[id]}
		for i, until := range []time.Time{starts[contentUsualDays+1], now} {
			if ctx.Err() != nil {
				return errors.Join(errs...)
			}
			day := contentDay{
				start: starts[contentUsualDays+i],
				until: until,
				app:   visitors[contentUsualDays+i],
				usual: upperMedian(visitors[i : contentUsualDays+i]),
			}
			errs = append(errs, s.contentOnDay(ctx, r, p, day, notes[id], res))
		}
	}
	return errors.Join(errs...)
}

// contentDay is one of a project's days, up to until: that day's end, or now.
type contentDay struct {
	start, until time.Time
	app, usual   int64 // the app's visitors on it, and on a usual day before it
}

// bar is the visitors that content must draw on d for a note.
func (d contentDay) bar() int64 {
	return max(contentMinVisitors, (d.usual+contentShare-1)/contentShare)
}

// windowStart is when the contentWindowDays that end with d start.
func (d contentDay) windowStart(loc *time.Location) time.Time {
	return daysBefore(loc, d.start, contentWindowDays-1)
}

// daysBefore returns the start of the local day n days before the one that
// starts at day.
func daysBefore(loc *time.Location, day time.Time, n int) time.Time {
	return dayStarts(loc, day, n+1)[0]
}

// contentOnDay judges the content that drew enough of p's visitors on d. Content
// with a note, dismissed or not, extends it while its first event is in the
// window. The rest may be new. notes are all of p's, by group key.
func (s *Service) contentOnDay(ctx context.Context, r reader, p Project, d contentDay, notes map[string]*coreannotations.PugNote, res *Result) error {
	if d.app < d.bar() {
		return nil
	}
	project := slog.String("project_id", p.ID)
	busy, err := r.dayContent(ctx, p.ID, d.start, d.until, d.bar())
	if err != nil {
		return failed(ctx, "read a day's content", err, project)
	}
	var (
		unseen []opened
		errs   []error
	)
	for _, o := range busy {
		n := notes[contentKey(o.id)]
		switch {
		case cleanValue(o.id) != o.id:
			res.Candidates++
			res.Skipped++
			slog.DebugContext(ctx, "not judged as a content launch", project,
				slog.String("group_key_digest", keyDigest(contentKey(o.id))), slog.String("reason", "a note can't print its id"))
		case n == nil:
			unseen = append(unseen, o)
		default:
			stored, _ := n.Details.(*annotationsv1.ContentLaunchDetails)
			if !stored.GetFirstEventTime().AsTime().Before(d.windowStart(p.Loc)) && n.Span.Start.Before(d.until) {
				errs = append(errs, s.extendContent(ctx, r, p, d, n, o, res))
			}
		}
	}
	if len(unseen) == 0 || ctx.Err() != nil || notedOn(notes, d) {
		return errors.Join(errs...)
	}
	return errors.Join(append(errs, s.noteContent(ctx, r, p, d, unseen, res))...)
}

// notedOn reports whether one of notes starts on d, dismissed or not.
func notedOn(notes map[string]*coreannotations.PugNote, d contentDay) bool {
	for _, n := range notes {
		if !n.Span.Start.Before(d.start) && n.Span.Start.Before(d.until) {
			return true
		}
	}
	return false
}

// noteContent notes the one of unseen, a day's content without a note, that drew
// the most visitors of those nobody opened in the contentHistoryDays before the
// window. It looks at the last contentScreenDays of those first, which finds an
// app's older content soon, and gives up when the app sent an id on fewer than
// contentMinDays of them.
func (s *Service) noteContent(ctx context.Context, r reader, p Project, d contentDay, unseen []opened, res *Result) error {
	project := slog.String("project_id", p.ID)
	property, window := unseen[0].property, d.windowStart(p.Loc)
	screen := daysBefore(p.Loc, window, contentScreenDays)
	unseen, err := r.neverOpened(ctx, p.ID, property, unseen, screen, window)
	if err != nil {
		return failed(ctx, "read content's last weeks", err, project)
	}
	if len(unseen) == 0 {
		return nil
	}
	res.Candidates++
	days, err := r.daysWithID(ctx, p.ID, property, p.Loc, screen, window)
	if err != nil {
		return failed(ctx, "read the days with content", err, project)
	}
	if days < contentMinDays {
		return nil
	}
	unseen, err = r.neverOpened(ctx, p.ID, property, unseen, daysBefore(p.Loc, window, contentHistoryDays), screen)
	if err != nil {
		return failed(ctx, "read content's history", err, project)
	}
	if len(unseen) == 0 {
		return nil
	}
	o := unseen[0]
	first, err := r.firstOpened(ctx, p.ID, o.content, window, d.until)
	if err != nil {
		return failed(ctx, "read content's first opening", err, project)
	}
	name, err := r.contentName(ctx, p.ID, o.content, d.start, d.until)
	if err != nil {
		return failed(ctx, "read content's name", err, project)
	}
	span := coreannotations.Span{Start: later(o.first, first).Truncate(halfHour), End: halfEnd(o.last.Truncate(halfHour), d.until)}
	return s.writeContent(ctx, p, nil, span, contentDetails(o, d, first, name), res)
}

// neverOpened returns those of content, all with their id in property, that no
// event of [from, before) opened, in their order.
func (r reader) neverOpened(ctx context.Context, projectID, property string, content []opened, from, before time.Time) ([]opened, error) {
	ids := make([]string, len(content))
	for i, o := range content {
		ids[i] = o.id
	}
	known, err := r.openedBefore(ctx, projectID, property, ids, from, before)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(content), func(o opened) bool { return known[o.id] }), nil
}

// contentDetails are the details of the note of o, whose busiest day is d.
func contentDetails(o opened, d contentDay, first time.Time, name string) *annotationsv1.ContentLaunchDetails {
	b := annotationsv1.ContentLaunchDetails_builder{
		IdProperty:             proto.String(o.property),
		ContentId:              proto.String(o.id),
		FirstEventTime:         timestamppb.New(first),
		PeakDayVisitorCount:    proto.Int64(o.visitors),
		PeakDayStartTime:       timestamppb.New(d.start),
		PeakDayAppVisitorCount: proto.Int64(d.app),
		UsualDailyVisitorCount: proto.Int64(d.usual),
	}
	if name != "" {
		b.DisplayName = proto.String(name)
	}
	return b.Build()
}

// extendContent grows content's note n to cover d, on which o says who opened
// it. d becomes its busiest day when it drew more than that one, and what the
// note says of its busiest day, the name included, is then d's. It is written
// only when its span or its details changed.
func (s *Service) extendContent(ctx context.Context, r reader, p Project, d contentDay, n *coreannotations.PugNote, o opened, res *Result) error {
	stored, _ := n.Details.(*annotationsv1.ContentLaunchDetails)
	details := stored
	same := stored.GetPeakDayStartTime().AsTime().Equal(d.start)
	if same || o.visitors > stored.GetPeakDayVisitorCount() {
		name := stored.GetDisplayName()
		if !same || name == "" {
			var err error
			if name, err = r.contentName(ctx, p.ID, o.content, d.start, d.until); err != nil {
				return failed(ctx, "read content's name", err, slog.String("project_id", p.ID))
			}
		}
		details = contentDetails(o, d, stored.GetFirstEventTime().AsTime(), name)
	}
	span := coreannotations.Span{Start: n.Span.Start, End: later(n.Span.End, halfEnd(o.last.Truncate(halfHour), d.until))}
	if sameSpan(span, n.Span) && proto.Equal(details, stored) {
		return nil
	}
	return s.writeContent(ctx, p, n, span, details, res)
}

// writeContent writes a content launch note over span. live is the note the pass
// read for the content, which the write extends, or nil for a new note. Content
// has one, ever, so any note of its key is the one to extend.
func (s *Service) writeContent(ctx context.Context, p Project, live *coreannotations.PugNote, span coreannotations.Span,
	d *annotationsv1.ContentLaunchDetails, res *Result,
) error {
	return s.note(ctx, s.cfg.ContentLaunches, coreannotations.PugNoteWrite{
		ProjectID: p.ID,
		Origin:    annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH,
		GroupKey:  contentKey(d.GetContentId()),
		Live:      live,
		Span:      span,
		Text:      contentLaunchText(d, p.Loc),
		Details:   d,
		Emoji:     contentEmoji,
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
}

// contentLaunchText words a content launch note: what is new, its busiest day's
// visitors and their share of the app's and, when it came on an earlier day, the
// day it was first opened.
func contentLaunchText(d *annotationsv1.ContentLaunchDetails, loc *time.Location) string {
	peakDay := d.GetPeakDayStartTime().AsTime()
	text := fmt.Sprintf("%s drew %s visitors on %s, %s of the app's that day.", newContent(d), thousands(d.GetPeakDayVisitorCount()),
		localDate(loc, peakDay).Format("Jan 2"), percent(d.GetPeakDayVisitorCount(), d.GetPeakDayAppVisitorCount()))
	if first := d.GetFirstEventTime().AsTime(); !localDate(loc, first).Equal(localDate(loc, peakDay)) {
		text += " First opened on " + dayDate(loc, first, peakDay) + "."
	}
	return text
}

// newContent says what is new: by its name, else by an id that people can read,
// else only by its kind.
func newContent(d *annotationsv1.ContentLaunchDetails) string {
	kind := strings.TrimSuffix(strings.TrimSuffix(d.GetIdProperty(), "_id"), "Id")
	switch name, id := d.GetDisplayName(), d.GetContentId(); {
	case name != "":
		return "New " + kind + ` "` + name + `"`
	case readableID(id):
		return "New " + kind + " " + id
	case kind == "content", kind == "audio":
		return "New " + kind
	}
	return "A new " + kind
}

// uuidShape matches a UUID.
var uuidShape = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// machineRun is how many letters and digits in a row, both among them, make an
// id one that only a machine reads.
const machineRun = 12

// readableID reports whether a person can read id: it isn't a UUID, and has no
// machineRun letters and digits in a row with both among them.
func readableID(id string) bool {
	if uuidShape.MatchString(id) {
		return false
	}
	for _, run := range strings.FieldsFunc(id, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		if len([]rune(run)) >= machineRun && strings.ContainsFunc(run, unicode.IsLetter) && strings.ContainsFunc(run, unicode.IsDigit) {
			return false
		}
	}
	return true
}
