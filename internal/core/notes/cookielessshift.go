package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The cookieless shift rule's values: docs/architecture/notes-pass.md's
// "Cookieless shifts".
const (
	// shiftMinPoints is how many percentage points the cookieless share of each
	// of a shift's two days is from the share of the days before.
	shiftMinPoints = 30
	// shiftMinVisitors is the fewest visitors that each of the two days has.
	shiftMinVisitors = 20
	// shiftDaysBefore is the most days before a shift that it is judged
	// against.
	shiftDaysBefore = 14
	// shiftMinVisitorsBefore is the fewest visitors those days have in all.
	shiftMinVisitorsBefore = 50
	// shiftFreshDays is how many days ago the second day of a shift can be for a
	// pass to note it: a week, so that a shift is still noted after passes that
	// failed, or when the switch goes on.
	shiftFreshDays = 7
	// shiftReplayDays are the days that each pass looks for a shift's first day
	// on. An older shift isn't noted, but the days before it stop counting, as
	// they do after a noted one.
	shiftReplayDays = 28
	// shiftReadDays are the whole days each pass reads: those, the days before
	// the first of them, and the day after the last.
	shiftReadDays = shiftDaysBefore + shiftReplayDays + 1
)

// cookielessShiftKey is the group key of every cookieless shift note: a project
// has one cookieless share.
const cookielessShiftKey = "project"

// shiftEmoji is a cookie.
var shiftEmoji = string(rune(0x1F36A))

// dailyMix is a project's visitors on each of a run of days, and the cookieless
// ones among them.
type dailyMix struct{ visitors, cookieless []int64 }

// shift is a move of a project's cookieless share that lasted two days, and the
// counts it was judged by. Each day's visitors are counted on their own, then
// summed: a cookieless visitor's id changes every day, so distinct ids over
// several days would count that visitor once a day and any other only once.
type shift struct {
	day                              int // its first day
	visitors, cookieless             int64
	daysBefore                       int
	visitorsBefore, cookielessBefore int64
}

// findShifts is the rule: it returns the shifts of a project's cookieless share
// over the days c, oldest first. A shift is judged against the days before it,
// but for those before the project's first visitors, and those up to the first
// day of the shift before it. So a change that lasts is one shift, and a change
// back is another. noted is the first day of the project's last noted shift, or
// -1 for none.
func findShifts(c dailyMix, noted int) []shift {
	first := slices.IndexFunc(c.visitors, func(v int64) bool { return v > 0 })
	var shifts []shift
	for day := shiftDaysBefore; day+1 < len(c.visitors); day++ {
		from := max(day-shiftDaysBefore, first, noted+1)
		s := shift{
			day:        day,
			visitors:   c.visitors[day] + c.visitors[day+1],
			cookieless: c.cookieless[day] + c.cookieless[day+1],
			daysBefore: day - from,
		}
		for i := from; i < day; i++ {
			s.visitorsBefore += c.visitors[i]
			s.cookielessBefore += c.cookieless[i]
		}
		if way := s.moved(c, day); way != 0 && way == s.moved(c, day+1) {
			shifts = append(shifts, s)
			noted = day
		}
	}
	return shifts
}

// moved returns 1 when the cookieless share on day is at least shiftMinPoints
// above the share of the days before s, -1 when it is at least as far below,
// and 0 when it is closer or either has too few visitors to tell.
func (s shift) moved(c dailyMix, day int) int {
	visitors := c.visitors[day]
	if visitors < shiftMinVisitors || s.visitorsBefore < shiftMinVisitorsBefore {
		return 0
	}
	// The difference of the two shares in percentage points, times both numbers
	// of visitors, which keeps it whole.
	points := 100 * (c.cookieless[day]*s.visitorsBefore - s.cookielessBefore*visitors)
	switch bar := shiftMinPoints * visitors * s.visitorsBefore; {
	case points >= bar:
		return 1
	case points <= -bar:
		return -1
	default:
		return 0
	}
}

// cookielessShifts runs the cookieless shift source: it notes the first of two
// days on which a project's share of cookieless visitors was far from what it
// had been. Each zone's projects are judged on that zone's days. A zone that
// fails doesn't stop the others, and a note that fails stops only its project's
// later ones. The pass's deadline stops them all, since every read after it would
// fail too.
func (s *Service) cookielessShifts(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r := reader{ch: s.ch, now: now}
	for _, z := range byZone(projects) {
		if err := s.shiftsInZone(ctx, r, z, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(cutShort(ctx, "the cookieless shifts", errs)...)
}

// shiftsInZone finds the shifts of one zone's projects over its last
// shiftReadDays whole days, and notes the fresh ones. It stops at the pass's
// deadline, which cookielessShifts reports.
func (s *Service) shiftsInZone(ctx context.Context, r reader, z zoneProjects, now time.Time, res *Result) error {
	if ctx.Err() != nil {
		return nil
	}
	zone := slog.String("time_zone", z.loc.String())
	starts := dayStarts(z.loc, now, shiftReadDays+1)
	days, today := starts[:shiftReadDays], starts[shiftReadDays]
	// The cookieless ones first, so that visitors who come in between the two
	// reads can't make them outnumber all visitors.
	cookieless, err := r.dailyVisitors(ctx, z.ids, days, today, chq.Eq("cookieless", 1))
	if err != nil {
		return failed(ctx, "read the projects' cookieless visitors", err, zone)
	}
	// A project without any has no shift.
	if len(cookieless) == 0 {
		return nil
	}
	all, err := r.dailyVisitors(ctx, slices.Collect(maps.Keys(cookieless)), days, today)
	if err != nil {
		return failed(ctx, "read the projects' visitors", err, zone)
	}
	notes, err := s.notes.LivePugNotes(ctx, annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT, cookielessShiftKey, days[0])
	if err != nil {
		return failed(ctx, "look up the last cookieless shift notes", err, zone)
	}
	var errs []error
	for _, id := range z.ids {
		counts, ok := all[id]
		if !ok {
			continue
		}
		c := dailyMix{visitors: counts.visitors, cookieless: cookieless[id].visitors}
		// What is dated before the project was created is a wrong clock's or an import's.
		for day := range dayIndex(days, z.created[id]) {
			c.visitors[day], c.cookieless[day] = 0, 0
		}
		noted := -1
		if n := notes[id]; n != nil {
			// The note's day may be another zone's, if the project's changed since.
			noted = dayIndex(days, n.Span.Start)
		}
		for _, sh := range findShifts(c, noted) {
			if sh.day+1 < shiftReadDays-shiftFreshDays {
				continue
			}
			if ctx.Err() != nil {
				return errors.Join(errs...)
			}
			res.Candidates++
			span := coreannotations.Span{Start: days[sh.day], End: days[sh.day+1]}
			if err := s.writeShift(ctx, Project{ID: id, Loc: z.loc}, sh, span, res); err != nil {
				errs = append(errs, err)
				// The next pass looks for shifts after the project's last note only,
				// so a later shift's note would hide this one from it.
				break
			}
		}
	}
	return errors.Join(errs...)
}

// writeShift writes the note of a shift whose first day is span. It is always a
// new note: the write leaves one that ended since that day started to the pass
// that wrote it.
func (s *Service) writeShift(ctx context.Context, p Project, sh shift, span coreannotations.Span, res *Result) error {
	last, err := s.lastRelease(ctx, p, span.Start.Add(-lastReleaseWithin), span.End)
	if err != nil {
		return err
	}
	details := annotationsv1.CookielessShiftDetails_builder{
		VisitorCount:                   proto.Int64(sh.visitors),
		CookielessVisitorCount:         proto.Int64(sh.cookieless),
		PreviousVisitorCount:           proto.Int64(sh.visitorsBefore),
		PreviousCookielessVisitorCount: proto.Int64(sh.cookielessBefore),
		PreviousDayCount:               proto.Int32(int32(sh.daysBefore)),
		LastRelease:                    last,
	}.Build()
	return s.note(ctx, s.cfg.CookielessShifts, coreannotations.PugNoteWrite{
		ProjectID:  p.ID,
		Origin:     annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT,
		GroupKey:   cookielessShiftKey,
		EndedAfter: span.Start,
		Span:       span,
		Text:       shiftText(details, span, p.Loc),
		Details:    details,
		Emoji:      shiftEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_DATA,
	}, res)
}

// shiftText words a cookieless shift note, its date in loc: the share since and
// before, then the visitors a day without the cookieless ones and with them.
// Those tell whether visitors came and went, or only the way they are counted
// changed.
func shiftText(d *annotationsv1.CookielessShiftDetails, span coreannotations.Span, loc *time.Location) string {
	const days = 2
	visitors, cookieless := d.GetVisitorCount(), d.GetCookielessVisitorCount()
	visitorsBefore, cookielessBefore := d.GetPreviousVisitorCount(), d.GetPreviousCookielessVisitorCount()
	daysBefore := int64(d.GetPreviousDayCount())

	share, shareBefore := ratio(100*cookieless, visitors), ratio(100*cookielessBefore, visitorsBefore)
	way := "up"
	if share < shareBefore {
		way = "down"
	}
	rest, restBefore := ratio(visitors-cookieless, days), ratio(visitorsBefore-cookielessBefore, daysBefore)
	without := "about " + thousands(restBefore) + " to " + thousands(rest)
	if restBefore == 0 {
		without = "0 to about " + thousands(rest)
	}
	return fmt.Sprintf("From %s, %d%% of visitors are cookieless, %s from %d%%. "+
		"Without them, visitors went from %s a day; with them, from %s to %s. "+
		"The consent banner or SDK setup may have changed.%s",
		localDate(loc, span.Start).Format("Jan 2"), share, way, shareBefore,
		without, thousands(ratio(visitorsBefore, daysBefore)), thousands(ratio(visitors, days)),
		lastReleaseText(d.GetLastRelease(), loc))
}

// ratio returns a over b, rounded half up.
func ratio(a, b int64) int64 { return int64(math.Round(float64(a) / float64(b))) }
