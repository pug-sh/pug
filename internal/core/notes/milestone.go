package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/bursts"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The best day rule's values: docs/architecture/notes-pass.md's "Milestones".
const (
	// bestMinVisitors is the fewest visitors a best day has.
	bestMinVisitors = 20
	// bestGateDays are the days before today that the pass reads for every
	// project. Only a project whose today passes the best of them is read
	// further back.
	bestGateDays = 28
	// bestHistoryDays are the days before today that a best day is judged
	// against.
	bestHistoryDays = 400
	// bestMinHistoryDays is the fewest of those days with visitors, since the
	// project was created, that it needs to be judged, so that a new project's
	// every day isn't its best yet.
	bestMinHistoryDays = 28
	// burstSettle is how far behind now a pass counts the visitors of best
	// days. By then the burst pass, which takes 3 minutes at most, has counted
	// them in a burst's note if it ever will.
	burstSettle = bursts.NotedWithin + 5*time.Minute
)

// visitorMarks are the round numbers of visitors that a day can be a
// project's first to reach.
var visitorMarks = []int64{100, 500, 1_000, 5_000, 10_000, 50_000, 100_000}

// bestDayKey is the group key of every best day note: a project has one run of
// best days at a time.
const bestDayKey = "best-day"

// milestoneEmoji is a trophy.
var milestoneEmoji = string(rune(0x1F3C6))

// beatsBest reports whether a day of today visitors beats a best day of best:
// it has at least bestMinVisitors, and at least a tenth more than best.
func beatsBest(today, best int64) bool {
	return today >= bestMinVisitors && 10*today >= 11*best
}

// markReached returns the highest of visitorMarks that a day of today visitors
// reaches and a best day of best didn't, or 0 for none.
func markReached(best, today int64) int64 {
	var mark int64
	for _, m := range visitorMarks {
		if best < m && m <= today {
			mark = m
		}
	}
	return mark
}

// isBestDay is the rule: a day of today visitors beats best, the best day
// before it, or reaches one of visitorMarks that no day before it did. older is
// the most visitors on a day before those best was taken from, or 0.
func isBestDay(today, best, older int64) bool {
	return beatsBest(today, best) || markReached(max(best, older), today) > 0
}

// dayCount is a day's visitors, and when it starts.
type dayCount struct {
	visitors int64
	start    time.Time
}

// bestPassed returns the best day that a best day of count visitors passed:
// recent, the best of the bestHistoryDays before it, or older, the best day
// before those, when that had more. cut is whether older had at least count, so
// that the day passed only recent.
func bestPassed(count int64, recent, older dayCount) (prev dayCount, cut bool) {
	switch {
	case older.visitors <= recent.visitors:
		return recent, false
	case older.visitors < count:
		return older, false
	}
	return recent, true
}

// dailyCounts are a project's visitors on each of a run of days, and the start
// of each day's last half hour with any.
type dailyCounts struct {
	visitors []int64 // as a chart counts them
	// least and most bound how many of them were people, once leaveOut has taken
	// out the visitors of bursts. A day is judged by its least, against the most
	// of the days before it, so that what pug can't tell never makes it the best.
	least, most []int64
	last        []time.Time // zero for a day with none
}

// leaveOut takes the visitors of bursts out of c's least and most. c's days
// start at starts, and the last of them ends at end. A burst's note tells how
// many visitors came over its span, but not how many of them came on each side
// of a midnight, nor which of them another note counts too. So a day's least
// loses every burst that reaches the day, whole. Its most loses only what is
// sure: the days a burst reaches had, together, no more people than their
// visitors less the burst's, so neither had any of them.
func (c dailyCounts) leaveOut(bursts []coreannotations.BurstVisitors, starts []time.Time, end time.Time) {
	for _, b := range bursts {
		if b.Span.End.Before(starts[0]) || !b.Span.Start.Before(end) {
			continue
		}
		first, last := max(dayIndex(starts, b.Span.Start), 0), dayIndex(starts, b.Span.End)
		var all int64
		for i := first; i <= last; i++ {
			all += c.visitors[i]
			c.least[i] = max(c.least[i]-b.Count, 0)
		}
		if b.Span.Start.Before(starts[0]) || !b.Span.End.Before(end) {
			continue // some of its visitors may have come on none of the days
		}
		for i := first; i <= last; i++ {
			c.most[i] = min(c.most[i], max(all-b.Count, 0))
		}
	}
}

// dayIndex returns the index of the day of starts that holds t, or -1 when t is
// before the first.
func dayIndex(starts []time.Time, t time.Time) int {
	i, found := slices.BinarySearchFunc(starts, t, time.Time.Compare)
	if found {
		return i
	}
	return i - 1
}

// chartPasses reports whether a chart shows more than best visitors on day i of
// c, with those of a burst.
func (c dailyCounts) chartPasses(i int, best int64) bool {
	return c.visitors[i] > best && c.visitors[i] > c.least[i]
}

// end returns when day i's last half hour with visitors ends, or until when that
// is earlier.
func (c dailyCounts) end(i int, until time.Time) time.Time { return halfEnd(c.last[i], until) }

// halfEnd returns when the half hour that starts at start ends, or now when
// that is earlier.
func halfEnd(start, now time.Time) time.Time {
	if end := start.Add(halfHour); end.Before(now) {
		return end
	}
	return now
}

// bestOf returns the most visitors of any day of visitors, and the index of the
// last day with that many.
func bestOf(visitors []int64) (best int64, day int) {
	for i, v := range visitors {
		if v >= best {
			best, day = v, i
		}
	}
	return best, day
}

// hasHistory reports whether a project had visitors on bestMinHistoryDays days
// since it was created. Day i of visitors is [starts[i], starts[i+1]).
func hasHistory(visitors []int64, starts []time.Time, created time.Time) bool {
	return daysCounted(visitors, starts, created, starts[len(visitors)]) >= bestMinHistoryDays
}

// daysCounted returns on how many of the days that ended by until a project had
// visitors, since it was created. Day i of visitors is [starts[i], starts[i+1]).
// A wrong clock or an import dates events before the project existed, so those
// days say nothing of how long pug has counted it.
func daysCounted(visitors []int64, starts []time.Time, created, until time.Time) int {
	days := 0
	for i, v := range visitors {
		if v > 0 && created.Before(starts[i+1]) && !starts[i+1].After(until) {
			days++
		}
	}
	return days
}

// milestones runs the milestone source. It notes a project's best day yet,
// and its first day to reach one of visitorMarks, and extends the note while
// each next day is a best day again; and it notes the day of a project's first
// visitors from AI assistants. Each zone's projects are judged on that zone's
// days, and a zone or a note that fails doesn't stop the rest. The pass's
// deadline does, since every read after it would fail too.
func (s *Service) milestones(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r := reader{ch: s.ch, now: now}
	settled := now.Add(-burstSettle).Truncate(halfHour)
	for _, z := range byZone(projects) {
		if err := s.bestDaysInZone(ctx, r, z, settled, &res); err != nil {
			errs = append(errs, err)
		}
		if err := s.firstAIInZone(ctx, r, z, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(cutShort(ctx, "the milestones", errs)...)
}

// bestDaysInZone judges one zone's projects' days on their visitors before
// settled, the end of a half hour, leaving out those of the bursts pug noted.
// Today is the day of the last half hour it counts, so that a day's last one is
// counted too. A project with a live note is judged against it; any other is a
// candidate when today passes the best of its last bestGateDays days. The new
// notes come first: each is written once, while a live one can grow on every
// pass, so passes that are cut short would never get past a zone's many live
// ones. It stops at the pass's deadline, which milestones reports.
func (s *Service) bestDaysInZone(ctx context.Context, r reader, z zoneProjects, settled time.Time, res *Result) error {
	if ctx.Err() != nil {
		return nil
	}
	lastHalf := settled.Add(-halfHour)
	starts := dayStarts(z.loc, lastHalf, bestGateDays+1)
	hstarts := dayStarts(z.loc, lastHalf, bestHistoryDays+1)
	zone := slog.String("time_zone", z.loc.String())
	days, err := r.dailyVisitors(ctx, z.ids, starts, settled)
	if err != nil {
		return failed(ctx, "read the projects' days", err, zone)
	}
	bursts, err := s.notes.BurstVisitors(ctx, hstarts[0])
	if err != nil {
		return failed(ctx, "read the projects' burst notes", err, zone)
	}
	for id, c := range days {
		c.leaveOut(bursts[id], starts, settled)
	}
	// A note whose last day is yesterday or today ended after yesterday
	// started. One whose last day was before ended by then, and today can't
	// extend it. Postgres stores microseconds.
	endedAfter := starts[bestGateDays-1].Add(time.Microsecond)
	live, err := s.notes.LivePugNotes(ctx, annotationsv1.Origin_ORIGIN_MILESTONE, bestDayKey, endedAfter)
	if err != nil {
		return failed(ctx, "look up live best day notes", err, zone)
	}
	var (
		cands, growing []string
		errs           []error
	)
	for _, id := range z.ids {
		c, ok := days[id]
		switch {
		case !ok:
		case live[id] != nil:
			growing = append(growing, id)
		// Against the days' least, so that this drops no project the longer history
		// would keep: that one also knows a burst that began before the first day.
		case isBestDay(c.least[bestGateDays], slices.Max(c.least[:bestGateDays]), 0):
			cands = append(cands, id)
		}
	}
	if len(cands) > 0 {
		errs = append(errs, s.noteBestDays(ctx, r, z, cands, days, bursts, hstarts, settled, endedAfter, res))
	}
	for _, id := range growing {
		if ctx.Err() != nil {
			break
		}
		errs = append(errs, s.extendBestDay(ctx, r, Project{ID: id, Loc: z.loc}, live[id], days[id], starts, settled, endedAfter, res))
	}
	return errors.Join(errs...)
}

// noteBestDays judges cands, those of one zone's projects without a live note
// whose today passes the best of their last bestGateDays days, against their
// longer history, and notes the best days among them. days has their visitors on
// those days and today; the history, the days that start at hstarts before the
// last, today, is one read for them all, and leaves out their bursts too.
func (s *Service) noteBestDays(ctx context.Context, r reader, z zoneProjects, cands []string, days map[string]dailyCounts,
	bursts map[string][]coreannotations.BurstVisitors, hstarts []time.Time, settled, endedAfter time.Time, res *Result,
) error {
	res.Candidates += len(cands)
	zone := slog.String("time_zone", z.loc.String())
	today := hstarts[bestHistoryDays]
	history, err := r.dailyVisitors(ctx, cands, hstarts[:bestHistoryDays], today)
	if err != nil {
		return failed(ctx, "read the candidates' history", err, zone)
	}
	for id, c := range history {
		c.leaveOut(bursts[id], hstarts[:bestHistoryDays], today)
	}
	cands = slices.DeleteFunc(cands, func(id string) bool {
		most := history[id].most
		best, _ := bestOf(most)
		return !hasHistory(most, hstarts, z.created[id]) || !isBestDay(days[id].least[bestGateDays], best, 0)
	})
	if len(cands) == 0 {
		return nil
	}
	older, err := r.bestBefore(ctx, cands, z.loc, hstarts[0])
	if err != nil {
		return failed(ctx, "read the candidates' older days", err, zone)
	}
	var errs []error
	for _, id := range cands {
		if ctx.Err() != nil {
			break
		}
		best, bestDay := bestOf(history[id].most)
		c := days[id]
		count := c.least[bestGateDays]
		if !isBestDay(count, best, older[id].visitors) {
			continue
		}
		prev, cut := bestPassed(count, dayCount{visitors: best, start: hstarts[bestDay]}, older[id])
		b := annotationsv1.BestDay_builder{
			PeakDayVisitorCount:         proto.Int64(count),
			PeakDayStartTime:            timestamppb.New(today),
			PreviousBestDayVisitorCount: proto.Int64(prev.visitors),
			PreviousBestDayStartTime:    timestamppb.New(prev.start),
			DayCount:                    proto.Int32(1),
		}
		if cut {
			b.HistoryCut = proto.Bool(true)
		} else if mark := markReached(prev.visitors, count); mark > 0 {
			b.MarkVisitorCount = proto.Int64(mark)
		}
		leftOut := c.chartPasses(bestGateDays, count)
		for i := range hstarts[:bestHistoryDays] {
			leftOut = leftOut || history[id].chartPasses(i, prev.visitors)
		}
		if leftOut {
			b.BurstsLeftOut = proto.Bool(true)
		}
		span := coreannotations.Span{Start: today, End: c.end(bestGateDays, settled)}
		if err := s.writeBestDay(ctx, Project{ID: id, Loc: z.loc}, nil, endedAfter, span, b.Build(), res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// extendBestDay judges a live best day note, whose last day is yesterday or
// today. Each of the note's days that c has becomes its best once it has more
// visitors than that. Mostly it is the last, which joined it as a best day, but
// visitors that come late can put an earlier one past it. Today joins the note
// when it is a best day past the note's best, and past the most people that any
// of c's days before it can have had, unless the note holds maxNoteDays already,
// and grows the note while it lasts. A note that is only the best in over a year
// becomes the best yet once its best day passes the better day before that. A
// note keeps its best when a day's count falls below it, as it does while a
// burst's note has visitors that c doesn't count yet. It is written only when its
// best or its end moves, or when a chart first shows more because of a burst: than
// its best on one of its days, or than the best day before it on one of c's days
// before them. Once it says that bursts are left out it goes on saying so, their
// notes dismissed or not: the best day before it stays as stored, without them.
func (s *Service) extendBestDay(ctx context.Context, r reader, p Project, n *coreannotations.PugNote, c dailyCounts,
	starts []time.Time, settled, endedAfter time.Time, res *Result,
) error {
	stored, _ := n.Details.(*annotationsv1.MilestoneDetails)
	d := stored.GetBestDay()
	var older dayCount // the better day, which the note doesn't keep
	if d.GetHistoryCut() {
		best, err := r.bestBefore(ctx, []string{p.ID}, p.Loc, dayStarts(p.Loc, n.Span.Start, bestHistoryDays+1)[0])
		if err != nil {
			return failed(ctx, "read a best day note's older days", err, slog.String("project_id", p.ID))
		}
		older = best[p.ID]
	}
	// The note ended in its last day, which is today when that is past today's
	// start, and yesterday otherwise.
	today, last := starts[bestGateDays], bestGateDays-1
	if n.Span.End.After(today) {
		last = bestGateDays
	}
	// The best day it stored is the one that holds that day's noon: in a zone the
	// project has changed to since, days start at other times.
	peak := d.GetPeakDayVisitorCount()
	peakDay := dayStarts(p.Loc, d.GetPeakDayStartTime().AsTime().Add(12*time.Hour), 1)[0]
	most := peak // the most people that a day before today can have had
	for i, start := range starts[:last+1] {
		if holdsDay(p.Loc, n.Span.Start, start) && c.least[i] > peak {
			peak, peakDay = c.least[i], start
		}
		most = max(most, c.most[i])
	}
	span := coreannotations.Span{Start: n.Span.Start, End: later(n.Span.End, c.end(last, settled))}
	todayCount := c.least[bestGateDays]
	if last < bestGateDays && holdsDay(p.Loc, span.Start, today) && isBestDay(todayCount, most, older.visitors) {
		last, peak, peakDay = bestGateDays, todayCount, today
		span.End = later(span.End, c.end(last, settled))
	}
	prev, cut := bestPassed(peak, dayCount{visitors: d.GetPreviousBestDayVisitorCount(), start: d.GetPreviousBestDayStartTime().AsTime()}, older)
	leftOut, first := d.GetBurstsLeftOut(), dayIndex(starts, span.Start)
	for i := range starts[:last+1] {
		best := peak
		if i < first {
			best = prev.visitors
		}
		leftOut = leftOut || c.chartPasses(i, best)
	}
	if peak == d.GetPeakDayVisitorCount() && !span.End.After(n.Span.End) && leftOut == d.GetBurstsLeftOut() {
		return nil
	}
	days := localDate(p.Loc, starts[last]).Sub(localDate(p.Loc, span.Start)) / (24 * time.Hour)
	b := annotationsv1.BestDay_builder{
		PeakDayVisitorCount:         proto.Int64(peak),
		PeakDayStartTime:            timestamppb.New(peakDay),
		PreviousBestDayVisitorCount: proto.Int64(prev.visitors),
		PreviousBestDayStartTime:    timestamppb.New(prev.start),
		DayCount:                    proto.Int32(int32(days) + 1),
	}
	if cut {
		b.HistoryCut = proto.Bool(true)
	} else if mark := markReached(prev.visitors, peak); mark > 0 {
		b.MarkVisitorCount = proto.Int64(mark)
	}
	if leftOut {
		b.BurstsLeftOut = proto.Bool(true)
	}
	return s.writeBestDay(ctx, p, n, endedAfter, span, b.Build(), res)
}

// later returns whichever of a and b is later.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// sameSpan reports whether a and b start and end at the same instants.
func sameSpan(a, b coreannotations.Span) bool { return a.Start.Equal(b.Start) && a.End.Equal(b.End) }

// writeBestDay writes a best day note over span, live while it ended no
// earlier than endedAfter. live is the note the pass read for p, which the
// write extends, or nil for a new note.
func (s *Service) writeBestDay(ctx context.Context, p Project, live *coreannotations.PugNote, endedAfter time.Time,
	span coreannotations.Span, d *annotationsv1.BestDay, res *Result,
) error {
	return s.note(ctx, s.cfg.Milestones, coreannotations.PugNoteWrite{
		ProjectID:  p.ID,
		Origin:     annotationsv1.Origin_ORIGIN_MILESTONE,
		GroupKey:   bestDayKey,
		EndedAfter: endedAfter,
		Live:       live,
		Span:       span,
		Text:       bestDayText(d, span, p.Loc),
		Details:    annotationsv1.MilestoneDetails_builder{BestDay: d}.Build(),
		Emoji:      milestoneEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
}

// bestDayText words a best day note, its dates in loc: the best of its days,
// the best day before them, and the round number of visitors one of them
// reached first, when one did. Short of a better day before the 400, it claims
// only the best day in over a year. It says that the counts leave out bursts'
// visitors when a chart shows more.
func bestDayText(d *annotationsv1.BestDay, span coreannotations.Span, loc *time.Location) string {
	peakDay := d.GetPeakDayStartTime().AsTime()
	counts := fmt.Sprintf("%s visitors on %s, past %s on %s",
		thousands(d.GetPeakDayVisitorCount()), dayDate(loc, peakDay, peakDay),
		thousands(d.GetPreviousBestDayVisitorCount()), dayDate(loc, d.GetPreviousBestDayStartTime().AsTime(), peakDay))
	if d.GetBurstsLeftOut() {
		counts += ", not counting likely automated ones"
	}
	counts += "."
	first, last := spanDays(span, loc)
	running := !first.Equal(last)
	mark := d.GetMarkVisitorCount()
	switch {
	case d.GetHistoryCut() && running:
		return "Best days in over a year, " + dateRange(span, loc) + ": " + counts
	case d.GetHistoryCut():
		return "Best day in over a year: " + counts
	case running && mark > 0:
		return "Best days yet, " + dateRange(span, loc) + ": " + counts + " No earlier day reached " + thousands(mark) + "."
	case running:
		return "Best days yet, " + dateRange(span, loc) + ": " + counts
	case mark > 0:
		return "First " + thousands(mark) + "-visitor day: " + counts
	}
	return "Best day yet: " + counts
}

// dayDate gives the local date of the day holding t as "Jan 2", with its year
// when that isn't the year of the day holding ref.
func dayDate(loc *time.Location, t, ref time.Time) string {
	return shortDate(localDate(loc, t), localDate(loc, ref))
}

// shortDate writes the date day, with its year when that isn't ref's.
func shortDate(day, ref time.Time) string {
	if day.Year() != ref.Year() {
		return day.Format("Jan 2, 2006")
	}
	return day.Format("Jan 2")
}

// thousands writes n, which must not be negative, with a comma between each
// group of three digits: 12,345.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// dailyVisitors returns, for each of projectIDs with any under more conditions,
// its visitors on each of the days that start at starts, consecutive days of
// which the last ends at end, and the start of each day's last half hour with
// any, in one read. A day's visitors are each counted once. The read merges each
// half hour first, then puts it in the last day that starts at or before it, by
// the starts themselves rather than ClickHouse's zone functions: a lookup a half
// hour rather than a row, so that 400 days stay cheap.
func (r reader) dailyVisitors(ctx context.Context, projectIDs []string, starts []time.Time, end time.Time, more ...chq.Condition) (map[string]dailyCounts, error) {
	return r.visitorsByDay(ctx, everyEvent, projectIDs, starts, end, more...)
}

// visitorsByDay is dailyVisitors over the rollup's rows that events picks.
func (r reader) visitorsByDay(ctx context.Context, events chq.Condition, projectIDs []string, starts []time.Time, end time.Time, more ...chq.Condition) (map[string]dailyCounts, error) {
	seconds := make([]int64, len(starts))
	for i, start := range starts {
		seconds[i] = start.Unix()
	}
	halves := chq.NewQuery().
		Select("project_id", "bucket", "uniqMergeState(uniq_state) AS state").
		From(rollup30m.Table).
		Where(counted(events, starts[0], end, chq.In("project_id", projectIDs))...).
		Where(more...).
		GroupBy("project_id", "bucket")
	query, args, err := chq.NewQuery().
		With("halves", halves).
		Select("project_id").
		SelectExpr("arrayLastIndex(x -> x <= toUnixTimestamp(bucket), ?) AS day", seconds).
		Select("uniqMerge(state) AS visitors", "max(bucket) AS last_half").
		From("halves").
		GroupBy("project_id", "day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the daily visitors query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read daily visitors: %w", err)
	}
	defer rows.Close()
	out := make(map[string]dailyCounts, len(projectIDs))
	for rows.Next() {
		var (
			projectID string
			day       uint32 // arrayLastIndex's type
			visitors  uint64
			last      time.Time
		)
		if err := rows.Scan(&projectID, &day, &visitors, &last); err != nil {
			return nil, fmt.Errorf("scan a project's day: %w", err)
		}
		c, ok := out[projectID]
		if !ok {
			c = dailyCounts{
				visitors: make([]int64, len(starts)),
				least:    make([]int64, len(starts)),
				most:     make([]int64, len(starts)),
				last:     make([]time.Time, len(starts)),
			}
			out[projectID] = c
		}
		// day is 1-based.
		if day >= 1 && int(day) <= len(starts) {
			n := int64(visitors)
			c.visitors[day-1], c.least[day-1], c.most[day-1] = n, n, n
			c.last[day-1] = last
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read daily visitors: %w", err)
	}
	return out, nil
}

// bestBefore returns, for each of projectIDs with any, the best of loc's days
// before end, back to its first, the latest on a tie. ClickHouse finds each half
// hour's day here, since an event can be dated decades back, which makes more
// days than dailyVisitors could take the starts of. That is the day of its last
// second: a day starts with the half hour that holds local midnight, as
// dayStarts has it.
func (r reader) bestBefore(ctx context.Context, projectIDs []string, loc *time.Location, end time.Time) (map[string]dayCount, error) {
	days := chq.NewQuery().
		Select("project_id").
		SelectExpr("toDate(bucket + ?, ?) AS day", int64(halfHour/time.Second)-1, loc.String()).
		Select("uniqMerge(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(totals(time.Unix(0, 0), end, chq.In("project_id", projectIDs))...).
		GroupBy("project_id", "day")
	query, args, err := chq.NewQuery().
		With("days", days).
		Select("project_id", "max(visitors)", "argMax(day, (visitors, day))").
		From("days").
		GroupBy("project_id").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the best day before query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read best days before: %w", err)
	}
	defer rows.Close()
	out := make(map[string]dayCount, len(projectIDs))
	for rows.Next() {
		var (
			projectID string
			visitors  uint64
			day       time.Time // its date, whatever the zone
		)
		if err := rows.Scan(&projectID, &visitors, &day); err != nil {
			return nil, fmt.Errorf("scan a project's best day before: %w", err)
		}
		y, m, d := day.Date()
		out[projectID] = dayCount{visitors: int64(visitors), start: dayStart(loc, y, m, d)}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read best days before: %w", err)
	}
	return out, nil
}
