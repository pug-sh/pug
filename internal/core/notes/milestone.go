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
	// bestMaxSpan is the longest a best day note grows.
	bestMaxSpan = 90 * 24 * time.Hour
	// burstSettle is how far behind now a pass counts the visitors of best
	// days. By then the burst pass has noted any burst they came in: its last
	// pass to see a visitor starts within 30 minutes of them, and takes 3 at
	// most.
	burstSettle = 40 * time.Minute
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
// before it, or reaches one of visitorMarks that best didn't. cut is whether
// a day before those best was taken from had more visitors, which might have
// reached the mark, so that only beating best counts.
func isBestDay(today, best int64, cut bool) bool {
	return beatsBest(today, best) || (!cut && markReached(best, today) > 0)
}

// dailyCounts are a project's visitors on each of a run of days, how many more
// leaveOut left out of each, and the start of each day's last half hour with
// any.
type dailyCounts struct {
	visitors []int64
	leftOut  []int64
	last     []time.Time // zero for a day with none
}

// leaveOut takes the visitors of bursts out of c, whose days start at starts
// and the last of which ends at end. A burst's note doesn't tell how many of
// them came on each side of a midnight, so they are left out of both days, all
// of them, and neither day counts one.
func (c dailyCounts) leaveOut(bursts []coreannotations.BurstVisitors, starts []time.Time, end time.Time) {
	for _, b := range bursts {
		for i, start := range starts {
			dayEnd := end
			if i+1 < len(starts) {
				dayEnd = starts[i+1]
			}
			if b.Span.Start.Before(dayEnd) && !b.Span.End.Before(start) {
				n := min(b.Count, c.visitors[i])
				c.visitors[i] -= n
				c.leftOut[i] += n
			}
		}
	}
}

// chartPasses reports whether day i of c had more than best visitors when those
// leaveOut left out are counted, as a chart counts them.
func (c dailyCounts) chartPasses(i int, best int64) bool {
	return c.leftOut[i] > 0 && c.visitors[i]+c.leftOut[i] > best
}

// end returns when day i's last half hour with visitors ends, or now when that
// is earlier.
func (c dailyCounts) end(i int, now time.Time) time.Time { return halfEnd(c.last[i], now) }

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
// since it was created. Day i of visitors is [starts[i], starts[i+1]). A wrong
// clock or an import dates events before the project existed, so those days say
// nothing of how long pug has counted it.
func hasHistory(visitors []int64, starts []time.Time, created time.Time) bool {
	days := 0
	for i, v := range visitors {
		if v > 0 && created.Before(starts[i+1]) {
			days++
		}
	}
	return days >= bestMinHistoryDays
}

// milestones runs the milestone source. It notes a project's best day yet,
// and its first day to reach one of visitorMarks, and extends the note while
// each next day is a best day again; and it notes the day of a project's first
// visitors from AI assistants. Each zone's projects are judged on that zone's
// days, and a zone or a note that fails doesn't stop the rest.
func (s *Service) milestones(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r, created := reader{ch: s.ch}, createdTimes(projects)
	settled := now.Add(-burstSettle).Truncate(halfHour)
	for _, z := range byZone(projects) {
		if err := s.bestDaysInZone(ctx, r, z, created, settled, &res); err != nil {
			errs = append(errs, err)
		}
		if err := s.firstAIInZone(ctx, r, z, created, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// bestDaysInZone judges one zone's projects' days on their visitors before
// settled, the end of a half hour, leaving out those of the bursts pug noted.
// Today is the day of the last half hour it counts, so that a day's last one is
// counted too. A project with a live note is judged against it; any other is a
// candidate when today passes the best of its last bestGateDays days, and only
// the candidates' longer history is read, in one read for the zone. created is
// when each project was created, by id.
func (s *Service) bestDaysInZone(ctx context.Context, r reader, z zoneProjects, created map[string]time.Time,
	settled time.Time, res *Result,
) error {
	lastHalf := settled.Add(-halfHour)
	starts := dayStarts(z.loc, lastHalf, bestGateDays+1)
	hstarts := dayStarts(z.loc, lastHalf, bestHistoryDays+1)
	today, yesterday := starts[bestGateDays], starts[bestGateDays-1]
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
	endedAfter := yesterday.Add(time.Microsecond)
	live, err := s.notes.LivePugNotes(ctx, annotationsv1.Origin_ORIGIN_MILESTONE, bestDayKey, endedAfter)
	if err != nil {
		return failed(ctx, "look up live best day notes", err, zone)
	}
	var (
		cands []string
		errs  []error
	)
	for _, id := range z.ids {
		c, ok := days[id]
		if !ok {
			continue
		}
		p := Project{ID: id, Loc: z.loc}
		if n := live[id]; n != nil {
			if err := s.extendBestDay(ctx, p, n, c, len(bursts[id]) > 0, starts, settled, endedAfter, res); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if isBestDay(c.visitors[bestGateDays], slices.Max(c.visitors[:bestGateDays]), false) {
			cands = append(cands, id)
		}
	}
	res.Candidates += len(cands)
	if len(cands) == 0 {
		return errors.Join(errs...)
	}

	history, err := r.dailyVisitors(ctx, cands, hstarts[:bestHistoryDays], today)
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "read the candidates' history", err, zone))...)
	}
	for id, c := range history {
		c.leaveOut(bursts[id], hstarts[:bestHistoryDays], today)
	}
	cands = slices.DeleteFunc(cands, func(id string) bool {
		visitors := history[id].visitors
		best, _ := bestOf(visitors)
		return !hasHistory(visitors, hstarts, created[id]) || !isBestDay(days[id].visitors[bestGateDays], best, false)
	})
	if len(cands) == 0 {
		return errors.Join(errs...)
	}
	older, err := r.bestBefore(ctx, cands, z.loc, hstarts[0])
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "read the candidates' older days", err, zone))...)
	}
	for _, id := range cands {
		prev, prevDay := bestOf(history[id].visitors)
		cut := older[id] > prev
		c := days[id]
		count := c.visitors[bestGateDays]
		if !isBestDay(count, prev, cut) {
			continue
		}
		b := annotationsv1.BestDay_builder{
			PeakDayVisitorCount:         proto.Int64(count),
			PeakDayStartTime:            timestamppb.New(today),
			PreviousBestDayVisitorCount: proto.Int64(prev),
			PreviousBestDayStartTime:    timestamppb.New(hstarts[prevDay]),
			DayCount:                    proto.Int32(1),
		}
		if cut {
			b.HistoryCut = proto.Bool(true)
		} else if mark := markReached(prev, count); mark > 0 {
			b.MarkVisitorCount = proto.Int64(mark)
		}
		leftOut := c.chartPasses(bestGateDays, count)
		for i := range hstarts[:bestHistoryDays] {
			leftOut = leftOut || history[id].chartPasses(i, prev)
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

// extendBestDay judges a live best day note, whose last day is its best and
// is yesterday or today. Yesterday is over, so its count and its end are final:
// the note takes them when they moved since. Today joins the note when it is a
// best day past the note's best, judged against the best day before the note
// stored on it, unless the note holds bestMaxSpan's days already, and grows the
// note while it lasts. A note keeps its best when a day's count falls below it,
// as it does while a burst's note has visitors that c doesn't count yet. It is
// written only when its best or its end moves. It goes on saying that bursts are
// left out while hasBursts, whether the project has a burst note left: a
// dismissed one's visitors count again.
func (s *Service) extendBestDay(ctx context.Context, p Project, n *coreannotations.PugNote, c dailyCounts, hasBursts bool,
	starts []time.Time, settled, endedAfter time.Time, res *Result,
) error {
	stored, _ := n.Details.(*annotationsv1.MilestoneDetails)
	d := stored.GetBestDay()
	today, yesterday := starts[bestGateDays], starts[bestGateDays-1]
	peak, peakDay := d.GetPeakDayVisitorCount(), d.GetPeakDayStartTime().AsTime()
	span := n.Span
	todayCount := c.visitors[bestGateDays]
	switch {
	case peakDay.Equal(today):
		peak = max(peak, todayCount)
		span.End = later(span.End, c.end(bestGateDays, settled))
	case peakDay.Equal(yesterday):
		peak = max(peak, c.visitors[bestGateDays-1])
		span.End = later(span.End, c.end(bestGateDays-1, settled))
		fits := localDate(p.Loc, today).Sub(localDate(p.Loc, span.Start)) < bestMaxSpan
		if fits && isBestDay(todayCount, peak, d.GetHistoryCut()) {
			peak, peakDay = todayCount, today
			span.End = later(span.End, c.end(bestGateDays, settled))
		}
	default:
		// Not a note this pass would have left live.
		return nil
	}
	if limit := span.Start.Add(bestMaxSpan); limit.Before(span.End) {
		span.End = limit
	}
	if peak == d.GetPeakDayVisitorCount() && !span.End.After(n.Span.End) {
		return nil
	}
	days := localDate(p.Loc, peakDay).Sub(localDate(p.Loc, span.Start)) / (24 * time.Hour)
	b := annotationsv1.BestDay_builder{
		PeakDayVisitorCount:         proto.Int64(peak),
		PeakDayStartTime:            timestamppb.New(peakDay),
		PreviousBestDayVisitorCount: proto.Int64(d.GetPreviousBestDayVisitorCount()),
		PreviousBestDayStartTime:    d.GetPreviousBestDayStartTime(),
		DayCount:                    proto.Int32(int32(days) + 1),
	}
	if d.GetHistoryCut() {
		b.HistoryCut = proto.Bool(true)
	} else if mark := markReached(d.GetPreviousBestDayVisitorCount(), peak); mark > 0 {
		b.MarkVisitorCount = proto.Int64(mark)
	}
	leftOut := d.GetBurstsLeftOut() && hasBursts
	for i, start := range starts {
		inNote := !start.Before(span.Start) && !start.After(peakDay)
		leftOut = leftOut || (inNote && c.chartPasses(i, peak))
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
	return s.note(ctx, s.cfg.Milestones, live != nil, coreannotations.PugNoteWrite{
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
// reached first, when one did. With days before the 400 the pass read, it
// claims only the best day in over a year. It says that the counts leave out
// bursts' visitors when a chart shows more.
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
	day := localDate(loc, t)
	if day.Year() != localDate(loc, ref).Year() {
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

// dailyVisitors returns, for each of projectIDs with any, its visitors on each
// of the days that start at starts, consecutive days of which the last ends at
// end, and the start of each day's last half hour with any, in one read. A
// day's visitors are each counted once. The read merges each half hour first,
// then puts it in the last day that starts at or before it, by the starts
// themselves rather than ClickHouse's zone functions: a lookup a half hour
// rather than a row, so that 400 days stay cheap.
func (r reader) dailyVisitors(ctx context.Context, projectIDs []string, starts []time.Time, end time.Time) (map[string]dailyCounts, error) {
	seconds := make([]int64, len(starts))
	for i, start := range starts {
		seconds[i] = start.Unix()
	}
	halves := chq.NewQuery().
		Select("project_id", "bucket", "uniqMergeState(uniq_state) AS state").
		From(rollup30m.Table).
		Where(totals(starts[0], end, chq.In("project_id", projectIDs))...).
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
			c = dailyCounts{visitors: make([]int64, len(starts)), leftOut: make([]int64, len(starts)), last: make([]time.Time, len(starts))}
			out[projectID] = c
		}
		// day is 1-based.
		if day >= 1 && int(day) <= len(starts) {
			c.visitors[day-1] = int64(visitors)
			c.last[day-1] = last
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read daily visitors: %w", err)
	}
	return out, nil
}

// bestBefore returns, for each of projectIDs with any, the most visitors it had
// on one of loc's days before end, back to its first. ClickHouse finds each half
// hour's day here, since an event can be dated decades back, which makes more
// days than dailyVisitors could take the starts of. That is the day of its last
// second: a day starts with the half hour that holds local midnight, as
// dayStarts has it.
func (r reader) bestBefore(ctx context.Context, projectIDs []string, loc *time.Location, end time.Time) (map[string]int64, error) {
	days := chq.NewQuery().
		Select("project_id").
		SelectExpr("toDate(bucket + ?, ?) AS day", int64(halfHour/time.Second)-1, loc.String()).
		Select("uniqMerge(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(totals(time.Unix(0, 0), end, chq.In("project_id", projectIDs))...).
		GroupBy("project_id", "day")
	query, args, err := chq.NewQuery().
		With("days", days).
		Select("project_id", "max(visitors)").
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
	out := make(map[string]int64, len(projectIDs))
	for rows.Next() {
		var (
			projectID string
			visitors  uint64
		)
		if err := rows.Scan(&projectID, &visitors); err != nil {
			return nil, fmt.Errorf("scan a project's best day before: %w", err)
		}
		out[projectID] = int64(visitors)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read best days before: %w", err)
	}
	return out, nil
}
