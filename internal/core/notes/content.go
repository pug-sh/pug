package notes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/goals"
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
	// contentBegunDays is how many days before the one judged the app must have
	// sent ids already: all of its content looks new in the first weeks after it
	// began to. That is the same day of the week, and leaves two weeks before the
	// window for its regular content to be opened in.
	contentBegunDays = 21
	// contentBegunVisitors is the fewest visitors who must have opened content
	// with an id that day, and contentBegunShare the part of a usual day's that
	// they must be too: one in contentBegunShare. A few people can try a version
	// with ids for weeks before it comes out.
	contentBegunVisitors = 5
	contentBegunShare    = 100
	// contentHistoryDays is how far back from the window a pass looks for
	// content's earlier events.
	contentHistoryDays = 90
	// contentLastPasses is time for two passes, the last that judge a day. They
	// come once the day's last visitors have had stepWindow to reach a goal, or,
	// while the source is off, once the day is over.
	contentLastPasses = 10 * time.Minute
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
// that day's last visitors came, so today's count them. The first passes of a
// day judge the day before yesterday ahead of both, for the goals that its last
// visitors reached since yesterday's last pass. While the source is off it judges
// only yesterday, in the first contentLastPasses of today: no note keeps what a
// pass found, so each would read the same new content's history again.
func (s *Service) contentInZone(ctx context.Context, r reader, z zoneProjects, now time.Time, res *Result) error {
	zone := slog.String("time_zone", z.loc.String())
	starts := dayStarts(z.loc, now, contentUsualDays+3)
	days := starts[contentUsualDays:] // the day before yesterday, yesterday and today
	ends := []time.Time{days[1], days[2], now}
	first, last := 1, 2
	switch on := s.cfg.ContentLaunches; {
	case on && now.Sub(days[1]) < stepWindow+contentLastPasses:
		first = 0
	case !on && now.Sub(days[2]) < contentLastPasses:
		last = 1
	case !on:
		return nil
	}
	ids, err := r.contentProjects(ctx, z.ids, days[first])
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
	var errs []error
	for i := first; i <= last; i++ {
		if ctx.Err() != nil {
			break
		}
		// Again for each day, since the one before can have changed a note that goes on.
		notes, err := s.notes.LivePugNotesByKey(ctx, annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH, ids, time.Time{})
		if err != nil {
			return errors.Join(append(errs, failed(ctx, "look up the content launch notes", err, zone))...)
		}
		for _, id := range z.ids {
			visitors := counts[id].visitors
			if len(visitors) == 0 || ctx.Err() != nil {
				continue
			}
			day := contentDay{
				start: days[i],
				until: ends[i],
				over:  i < 2,
				app:   visitors[contentUsualDays+i],
				usual: upperMedian(visitors[i : contentUsualDays+i]),
			}
			errs = append(errs, s.contentOnDay(ctx, r, Project{ID: id, Loc: z.loc, Created: z.created[id]}, day, notes[id], res))
		}
	}
	return errors.Join(errs...)
}

// contentDay is one of a project's days, up to until: that day's end once it is
// over, or now.
type contentDay struct {
	start, until time.Time
	over         bool
	app, usual   int64 // the app's visitors on it, and on a usual day before it
}

// bar is the visitors that content must draw on d for a note.
func (d contentDay) bar() int64 {
	return max(contentMinVisitors, (d.usual+contentShare-1)/contentShare)
}

// begunBar is the visitors who must have opened content with an id
// contentBegunDays before d.
func (d contentDay) begunBar() int64 {
	return max(contentBegunVisitors, (d.usual+contentBegunShare-1)/contentBegunShare)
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
		case CleanValue(o.id) != o.id:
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
// window. It asks first whether the app sent ids contentBegunDays before d, which
// reads one day at most, so that an app that began lately doesn't cost a read of
// its history on every pass.
func (s *Service) noteContent(ctx context.Context, r reader, p Project, d contentDay, unseen []opened, res *Result) error {
	project := slog.String("project_id", p.ID)
	property, window := unseen[0].property, d.windowStart(p.Loc)
	begun, err := r.sentIDs(ctx, p.ID, property,
		daysBefore(p.Loc, d.start, contentBegunDays), daysBefore(p.Loc, d.start, contentBegunDays-1), d.begunBar())
	if err != nil {
		return failed(ctx, "read whether an app sent ids three weeks before", err, project)
	}
	if !begun {
		return nil
	}
	ids := make([]string, len(unseen))
	for i, o := range unseen {
		ids[i] = o.id
	}
	known, err := r.openedBefore(ctx, p.ID, property, ids, daysBefore(p.Loc, window, contentHistoryDays), window)
	if err != nil {
		return failed(ctx, "read content's history", err, project)
	}
	i := slices.IndexFunc(unseen, func(o opened) bool { return !known[o.id] })
	if i < 0 {
		return nil
	}
	res.Candidates++
	o := unseen[i]
	first, err := r.firstOpened(ctx, p.ID, o.content, window, d.until)
	if err != nil {
		return failed(ctx, "read content's first opening", err, project)
	}
	if first.IsZero() {
		// The read of the day found openings, so this one came to a replica without them, or they were erased since. The
		// next pass reads again.
		res.Skipped++
		slog.DebugContext(ctx, "not judged as a content launch", project,
			slog.String("group_key_digest", keyDigest(contentKey(o.id))), slog.String("reason", "its first opening isn't there"))
		return nil
	}
	details, err := s.contentDetails(ctx, r, p, d, o, first, nil)
	if details == nil {
		return err
	}
	// d starts on a half hour too, so the note never starts before it.
	span := coreannotations.Span{Start: later(o.first, first).Truncate(halfHour), End: halfEnd(o.last.Truncate(halfHour), d.until)}
	return errors.Join(err, s.writeContent(ctx, p, nil, span, details, res))
}

// contentDetails returns the details of the note of o, first opened at first,
// whose busiest day is d. stored are the note's until now, or nil. With an error
// they lack what couldn't be read, which a later pass of the day reads again. They
// are nil when the note is better left as it is: past the pass's deadline, and
// when it would lose the goals it has, be they of d or of another day.
func (s *Service) contentDetails(ctx context.Context, r reader, p Project, d contentDay, o opened, first time.Time,
	stored *annotationsv1.ContentLaunchDetails,
) (*annotationsv1.ContentLaunchDetails, error) {
	project := slog.String("project_id", p.ID)
	hasGoals := len(stored.GetGoals()) > 0
	if !stored.GetPeakDayStartTime().AsTime().Equal(d.start) {
		stored = nil // what it says is of another day
	}
	name := stored.GetDisplayName()
	if name == "" {
		var err error
		if name, err = r.contentName(ctx, p.ID, o.content, d.start, d.until); err != nil {
			return nil, failed(ctx, "read content's name", err, project)
		}
	}
	reached, goalsErr := s.contentGoals(ctx, r, p.ID, d, o)
	if goalsErr != nil && (ctx.Err() != nil || hasGoals) {
		return nil, goalsErr
	}
	// That fewer still have time is no news by itself. When the visitors changed, the note is written anyway.
	if o.visitors == stored.GetPeakDayVisitorCount() && sameGoals(reached, stored.GetGoals()) {
		reached = stored.GetGoals()
	}
	b := annotationsv1.ContentLaunchDetails_builder{
		IdProperty:             proto.String(o.property),
		ContentId:              proto.String(o.id),
		FirstEventTime:         timestamppb.New(first),
		PeakDayVisitorCount:    proto.Int64(o.visitors),
		PeakDayStartTime:       timestamppb.New(d.start),
		PeakDayAppVisitorCount: proto.Int64(max(d.app, o.visitors)), // d.app was read first, so o can have a few more
		UsualDailyVisitorCount: proto.Int64(d.usual),
		Goals:                  reached,
	}
	if name != "" {
		b.DisplayName = proto.String(name)
	}
	var othersErr error
	switch {
	case stored.HasPeakDayOtherLaunchCount():
		b.PeakDayOtherLaunchCount = proto.Int64(stored.GetPeakDayOtherLaunchCount())
	case d.over && s.cfg.ContentLaunches: // switched off, there is no note to show the count
		window := d.windowStart(p.Loc)
		others, err := r.otherLaunches(ctx, p.ID, o.content, d.start, d.until, daysBefore(p.Loc, window, contentHistoryDays), window)
		if err != nil {
			othersErr = failed(ctx, "count the other new content", err, project)
			break
		}
		b.PeakDayOtherLaunchCount = proto.Int64(others)
	}
	return b.Build(), errors.Join(goalsErr, othersErr)
}

// contentGoals counts how o's visitors did on each of the project's goals, each
// within stepWindow of the first time they opened it on d.
func (s *Service) contentGoals(ctx context.Context, r reader, projectID string, d contentDay, o opened) ([]*annotationsv1.GoalOutcome, error) {
	project := slog.String("project_id", projectID)
	gs, err := s.goals.List(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("notes: read a content launch's goals: %w", err) // List logged it
	}
	if len(gs) == 0 {
		return nil, nil
	}
	q, err := ask(projectID, gs)
	if err != nil {
		return nil, failed(ctx, "read a content launch's goals", err, project)
	}
	counts, err := r.nextSteps(ctx, projectID, openingOf(o.content), q, coreannotations.Span{Start: d.start, End: d.until})
	if err != nil {
		return nil, failed(ctx, "read what new content's visitors did next", err, project)
	}
	return goalsReached(gs, counts[0], o.visitors), nil
}

// goalsReached is how new content's visitors did on each of gs, by c. A goal that
// none of them reached has no count, since pug can't tell whether it would have
// seen it. Someone can open the content between the read of its visitors and c's,
// so those who reached a goal and those who still can are visitors at most.
func goalsReached(gs []goals.Goal, c stepCounts, visitors int64) []*annotationsv1.GoalOutcome {
	out := make([]*annotationsv1.GoalOutcome, len(gs))
	for i, g := range gs {
		b := annotationsv1.GoalOutcome_builder{
			GoalId: proto.String(g.ID), GoalEtag: proto.String(g.Etag()), DisplayName: proto.String(g.DisplayName),
		}
		if c.did[i] > 0 {
			reached := min(c.did[i], visitors)
			b.VisitorCount, b.PendingVisitorCount = proto.Int64(reached), proto.Int64(min(c.pending[i], visitors-reached))
		}
		out[i] = b.Build()
	}
	return out
}

// extendContent grows content's note n to cover d, on which o says who opened
// it. d becomes its busiest day when it drew more than that one, and what the
// note says of its busiest day, the name included, is then d's. It is written
// only when its span or its details changed.
func (s *Service) extendContent(ctx context.Context, r reader, p Project, d contentDay, n *coreannotations.PugNote, o opened, res *Result) error {
	stored, _ := n.Details.(*annotationsv1.ContentLaunchDetails)
	details := stored
	var readErr error
	if stored.GetPeakDayStartTime().AsTime().Equal(d.start) || o.visitors > stored.GetPeakDayVisitorCount() {
		details, readErr = s.contentDetails(ctx, r, p, d, o, stored.GetFirstEventTime().AsTime(), stored)
		if details == nil {
			return readErr
		}
	}
	span := coreannotations.Span{Start: n.Span.Start, End: later(n.Span.End, halfEnd(o.last.Truncate(halfHour), d.until))}
	if sameSpan(span, n.Span) && proto.Equal(details, stored) {
		return readErr
	}
	return errors.Join(readErr, s.writeContent(ctx, p, n, span, details, res))
}

// writeContent writes a content launch note over span. live is the note the pass
// read for the content, which the write extends, or nil for a new note. Content
// has one, ever, so any note of its key is the one to extend. The write checks
// again that no other starts on a new note's day: a pass that lost the job's lock
// can run on beside the next one.
func (s *Service) writeContent(ctx context.Context, p Project, live *coreannotations.PugNote, span coreannotations.Span,
	d *annotationsv1.ContentLaunchDetails, res *Result,
) error {
	return s.note(ctx, s.cfg.ContentLaunches, coreannotations.PugNoteWrite{
		ProjectID: p.ID,
		Origin:    annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH,
		GroupKey:  contentKey(d.GetContentId()),
		Live:      live,
		OnlyIn:    dayHolding(p.Loc, span.Start),
		Span:      span,
		Text:      contentLaunchText(d, p.Loc),
		Details:   d,
		Emoji:     contentEmoji,
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
}

// contentLaunchText words a content launch note: what is new, its busiest day's
// visitors and their share of the app's, when it came on an earlier day the day it
// was first opened, which goals its visitors reached, and how many other new ones
// drew enough to be named.
func contentLaunchText(d *annotationsv1.ContentLaunchDetails, loc *time.Location) string {
	peakDay := d.GetPeakDayStartTime().AsTime()
	text := fmt.Sprintf("%s drew %s visitors on %s, %s of the app's that day.", newContent(d), thousands(d.GetPeakDayVisitorCount()),
		localDate(loc, peakDay).Format("Jan 2"), percent(d.GetPeakDayVisitorCount(), d.GetPeakDayAppVisitorCount()))
	if first := d.GetFirstEventTime().AsTime(); !localDate(loc, first).Equal(localDate(loc, peakDay)) {
		text += " First opened on " + dayDate(loc, first, peakDay) + "."
	}
	return withSentences(text, append(goalSentences(d.GetPeakDayVisitorCount(), d.GetGoals(), 1, thousands), othersSentence(d))...)
}

// othersSentence says how many other new ones drew enough on the busiest day to
// be named, or is "" for none and while nobody has counted them.
func othersSentence(d *annotationsv1.ContentLaunchDetails) string {
	switch n := d.GetPeakDayOtherLaunchCount(); n {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("1 other new one drew %d visitors or more.", contentMinVisitors)
	default:
		return fmt.Sprintf("%s other new ones drew %d visitors or more.", thousands(n), contentMinVisitors)
	}
}

// newContent says what is new: by its name, else by an id that people can read,
// else only by its kind.
func newContent(d *annotationsv1.ContentLaunchDetails) string {
	kind := strings.TrimSuffix(strings.TrimSuffix(d.GetIdProperty(), "_id"), "Id")
	switch name, id := d.GetDisplayName(), d.GetContentId(); {
	case name != "":
		return "New " + kind + ` "` + name + `"`
	case coreannotations.ReadableID(id):
		return "New " + kind + " " + id
	case kind == "content", kind == "audio":
		return "New " + kind
	}
	return "A new " + kind
}
