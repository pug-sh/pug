package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// The traffic gap rule's values: docs/architecture/notes-pass.md's "Traffic
// gaps".
const (
	// gapMinUsual is the smallest usual day a project is judged by.
	gapMinUsual = 20
	// gapStartFactor is how many times over blocks 0 and 1 must each fit in the
	// usual day for a new note. Visitors who only go back to normal after a long
	// launch or campaign can fit in it five times over.
	gapStartFactor = 10
	// gapFactor is how many times over they must fit in it for a live note to go
	// on, and in the same block a week before for a new one. fellTogether counts
	// projects by it too.
	gapFactor = 5
	// gapTogether is the fewest projects that must fall together to point at pug
	// itself. On a small server, two may really have stopped.
	gapTogether = 3
	// gapMaxSpan is the longest a gap note grows.
	gapMaxSpan = 90 * 24 * time.Hour
	// gapDays is how many days' visitors a gap note keeps at most, for the chart in
	// the email about it.
	gapDays  = 14
	blockLen = 24 * time.Hour
	// gapReadProjects is the most projects a read names, for the reason
	// maxZoneProjects is.
	gapReadProjects = maxZoneProjects
)

// gapKey is the group key of every gap note: a project has one gap at a time.
const gapKey = "project"

// gapEmoji is a warning sign.
var gapEmoji = string(rune(0x26A0))

// gapCounts are a project's visitors in each 24-hour block before end, block k
// covering [end-(k+1)*24h, end-k*24h), and its first and last half hours with
// events in the 31 blocks before end.
type gapCounts struct {
	blocks      [30]int64
	first, last time.Time // zero when the project has no events in those 31 blocks
}

// blockStart returns when block k before end starts.
func blockStart(end time.Time, k int) time.Time {
	return end.Add(-time.Duration(k+1) * blockLen)
}

// since leaves out what is dated before the project was created: a wrong clock's
// event, or an import's.
func (c gapCounts) since(created time.Time) gapCounts {
	if c.first.Before(created) {
		c.first = created
	}
	return c
}

// counted reports whether block k before end starts at or after the project's
// first events. A block before them is left out, not counted as zero. Blocks
// start earlier as k grows, so the counted ones are always 0 to some k.
func (c gapCounts) counted(end time.Time, k int) bool {
	return !blockStart(end, k).Before(c.first)
}

// daily returns the visitors in each of the last gapDays blocks before end that
// count, the earliest first.
func (c gapCounts) daily(end time.Time) []int64 {
	var out []int64
	for k := gapDays - 1; k >= 0; k-- {
		if c.counted(end, k) {
			out = append(out, c.blocks[k])
		}
	}
	return out
}

// gapUsual returns the usual day for blocks 0 and 1, and false until block 8
// counts, nine days after c.first: before that, a busy launch day can be most of
// the history, and a first quiet weekend has no week before to be compared with.
// The usual day is the smaller of two medians, of blocks 2 to 8, the week before,
// and of every block from 2 on that counts, so that the end of a short surge
// doesn't look like a stop.
func gapUsual(c gapCounts, end time.Time) (int64, bool) {
	if !c.counted(end, 8) {
		return 0, false
	}
	n := len(c.blocks)
	for !c.counted(end, n-1) {
		n--
	}
	return min(upperMedian(c.blocks[2:9]), upperMedian(c.blocks[2:n])), true
}

// quiet reports whether blocks 0 and 1 each fit in usual factor times over.
func (c gapCounts) quiet(usual, factor int64) bool {
	return factor*c.blocks[0] <= usual && factor*c.blocks[1] <= usual
}

// fell reports whether block k, 0 or 1, holds at most a fifth of usual, and of the
// same block a week before. The week before keeps a project with quiet weekends
// from a note every Monday. A block with no visitors is compared with it as if it
// had one, so that a weekend with none isn't a fall from one with four or fewer.
func (c gapCounts) fell(k int, usual int64) bool {
	return gapFactor*c.blocks[k] <= usual && gapFactor*max(c.blocks[k], 1) <= c.blocks[k+7]
}

// isGap applies the rule to a project with a usual day: it is at least 20, and
// blocks 0 and 1 each hold at most a tenth of it, and fell.
func isGap(c gapCounts, usual int64) bool {
	return usual >= gapMinUsual && c.quiet(usual, gapStartFactor) && c.fell(0, usual) && c.fell(1, usual)
}

// judgedGap is the counts of a project with a usual day of at least gapMinUsual.
type judgedGap struct {
	counts gapCounts
	usual  int64
}

// judgeGaps returns the counts of the projects that their blocks before end can
// judge.
func judgeGaps(projects []Project, counts map[string]gapCounts, end time.Time) map[string]judgedGap {
	judged := make(map[string]judgedGap, len(projects))
	for _, p := range projects {
		c := counts[p.ID].since(p.Created)
		if usual, ok := gapUsual(c, end); ok && usual >= gapMinUsual {
			judged[p.ID] = judgedGap{counts: c, usual: usual}
		}
	}
	return judged
}

// fellTogether returns how many of the judged projects fell in the same block, 0
// or 1, and whether that is so many that pug itself most likely lost their events:
// at least gapTogether, and half of the judged ones.
//
// Either block will do. Block 0 shows a loss a day before the first note over both
// would be due. Block 1 still shows it while some projects are back and others
// aren't yet. A fifth of the usual day and not a tenth, since a loss that starts or
// ends within a block leaves some of its visitors.
//
// A project counts even when older events would show that it was mostly quiet
// before: it had visitors all last week, and lost them when the others did.
func fellTogether(judged map[string]judgedGap) (int, bool) {
	var fell [2]int
	for _, j := range judged {
		for k := range fell {
			if j.counts.fell(k, j.usual) {
				fell[k]++
			}
		}
	}
	most := max(fell[0], fell[1])
	return most, most >= gapTogether && 2*most >= len(judged)
}

// upperMedian returns the upper middle value of vs, which must not be empty. It
// leaves vs in its order.
func upperMedian(vs []int64) int64 {
	sorted := slices.Sorted(slices.Values(vs))
	return sorted[len(sorted)/2]
}

// trafficGaps runs the traffic_gap source: it notes a project whose visitors
// fell far below usual for two days, as when its tracking stopped, and extends
// the note while they stay there. Its blocks are 24 hours long and end on the
// last whole half hour, in no zone; only the note's text is in the project's.
// Candidates counts the projects with a usual day to judge by, of at least 20.
// While too many of them fell together, it starts no note, and with its switch on
// fails if one was due, so that someone looks for what pug lost. A note that fails
// doesn't stop the rest. The pass's deadline does, since every read after it would
// fail too.
func (s *Service) trafficGaps(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var res Result
	if len(projects) == 0 {
		return res, nil
	}
	end := now.Truncate(halfHour)
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	r := reader{ch: s.ch, now: now}
	counts, err := r.readGapCounts(ctx, ids, end)
	if err != nil {
		return res, failed(ctx, "read the projects' 24-hour blocks", err)
	}
	// One read for every project: a project with no rows in the blocks still
	// has its note extended.
	live, err := s.notes.LivePugNotes(ctx, annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, gapKey, blockStart(end, 1))
	if err != nil {
		return res, failed(ctx, "look up live traffic gap notes", err)
	}
	judged := judgeGaps(projects, counts, end)
	res.Candidates = len(judged)
	fell, together := fellTogether(judged)
	held := 0
	var errs []error
	for _, p := range projects {
		if ctx.Err() != nil {
			break
		}
		var err error
		switch n, j := live[p.ID], judged[p.ID]; {
		case n != nil:
			err = s.extendGap(ctx, r, p, n, counts[p.ID], end, &res)
		case isGap(j.counts, j.usual):
			var due bool
			if j, due, err = noteDue(ctx, r, p, j, end); due && together {
				held++
			} else if due {
				err = s.noteGap(ctx, r, p, j, end, &res)
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if held > 0 {
		res.Skipped += held
		if err := s.heldBack(ctx, held, fell, len(judged)); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(cutShort(ctx, "the traffic gaps", errs)...)
}

// heldBack logs that held notes weren't started because fell of the judged
// projects fell together. With the switch on that fails the source, though nothing
// in the pass is broken: someone should look for what pug lost. Once a rebuild of
// the rollup has begun they may not have fallen at all, so it only warns of that.
func (s *Service) heldBack(ctx context.Context, held, fell, judged int) error {
	if rebuilt, err := s.rebuilt(ctx, slog.Int("held_back", held)); err != nil || rebuilt {
		return err
	}
	err := fmt.Errorf("held back %d: %d of %d projects fell far below usual on the same day, so pug itself may have lost their events; "+
		"none is written until their visitors return, or for about four days", held, fell, judged)
	if !s.cfg.TrafficGaps {
		slog.InfoContext(ctx, "pug would start no traffic gap notes", slogx.Error(err))
		return nil
	}
	return failed(ctx, "start traffic gap notes", err)
}

// noteDue judges a project's gap again if it has events before the 31 blocks read,
// which make it older than its counts say. Every block counts then, and those
// without visitors lower the usual day. It returns what the note is to say, and
// whether one is still due.
func noteDue(ctx context.Context, r reader, p Project, j judgedGap, end time.Time) (judgedGap, bool, error) {
	// From the half hour the project was created in, which can hold its first events
	// and starts before the project did: a block that starts with it doesn't count.
	older, err := r.firstEvents(ctx, []string{p.ID}, p.Created.Truncate(halfHour), j.counts.first)
	if err != nil {
		return judgedGap{}, false, failed(ctx, "read a project's first events", err, slog.String("project_id", p.ID))
	}
	if first, ok := older[p.ID]; ok {
		j.counts.first = first
		j.counts = j.counts.since(p.Created)
		j.usual, _ = gapUsual(j.counts, end)
	}
	return j, isGap(j.counts, j.usual), nil
}

// noteGap writes a new gap note over blocks 1 and 0.
func (s *Service) noteGap(ctx context.Context, r reader, p Project, j judgedGap, end time.Time, res *Result) error {
	span := coreannotations.Span{Start: blockStart(end, 1), End: end}
	fell := j.counts.fallenBy(end)
	return s.writeGap(ctx, r, p, nil, span, end, annotationsv1.TrafficGapDetails_builder{
		UsualDailyVisitorCount:   proto.Int64(j.usual),
		FirstWindowVisitorCount:  proto.Int64(j.counts.blocks[1]),
		SecondWindowVisitorCount: proto.Int64(j.counts.blocks[0]),
		DailyVisitorCounts:       j.counts.daily(end),
		LastVisitorTime:          timestamppb.New(j.counts.last),
		LastRelease:              s.lastRelease(ctx, p, fell.Add(-lastReleaseWithin), fell),
	}.Build(), res)
}

// fallenBy returns when the project's visitors had fallen, for blocks that make a gap. With none in block 0, that is the end of
// the last half hour with one. Otherwise it is two hours into block 1, which holds a tenth of a usual day at most, and that is
// about what two hours bring.
func (c gapCounts) fallenBy(end time.Time) time.Time {
	if c.blocks[0] == 0 {
		return c.last.Add(halfHour)
	}
	return blockStart(end, 1).Add(2 * time.Hour)
}

// extendGap moves a live gap note's end to end while the project is quiet in
// blocks 0 and 1, and was in every 24 hours that ended after the note did. Quiet is
// at most a fifth of the usual day stored on the note, never a new one, which the
// gap itself drags down. So a note that ended at a recovery stays ended when
// visitors fall again, whether or not a pass saw the recovery. A note grows to 90
// days at most, and is written only when its end moves; all its counts but the
// span's visitors and their daily average stay as stored.
func (s *Service) extendGap(ctx context.Context, r reader, p Project, n *coreannotations.PugNote, c gapCounts, end time.Time, res *Result) error {
	stored, _ := n.Details.(*annotationsv1.TrafficGapDetails)
	usual := stored.GetUsualDailyVisitorCount()
	if !c.quiet(usual, gapFactor) {
		return nil
	}
	span := coreannotations.Span{Start: n.Span.Start, End: end}
	if limit := n.Span.Start.Add(gapMaxSpan); limit.Before(span.End) {
		span.End = limit
	}
	if !span.End.After(n.Span.End) {
		return nil
	}
	busiest, err := r.busiestDay(ctx, p.ID, n.Span.End, span.End)
	if err != nil {
		return failed(ctx, "read the days since a traffic gap note ended", err, slog.String("project_id", p.ID))
	}
	if gapFactor*busiest > usual {
		return nil
	}
	return s.writeGap(ctx, r, p, n, span, end, annotationsv1.TrafficGapDetails_builder{
		UsualDailyVisitorCount:   proto.Int64(usual),
		FirstWindowVisitorCount:  proto.Int64(stored.GetFirstWindowVisitorCount()),
		SecondWindowVisitorCount: proto.Int64(stored.GetSecondWindowVisitorCount()),
		DailyVisitorCounts:       stored.GetDailyVisitorCounts(),
		LastVisitorTime:          stored.GetLastVisitorTime(),
		LastRelease:              stored.GetLastRelease(),
	}.Build(), res)
}

// writeGap writes a gap note over span, live while it ended no earlier than
// block 1's start, and sets what d says of the whole span. live is the note the
// pass read for p, which the write extends, or nil for a new note.
func (s *Service) writeGap(ctx context.Context, r reader, p Project, live *coreannotations.PugNote, span coreannotations.Span,
	end time.Time, d *annotationsv1.TrafficGapDetails, res *Result,
) error {
	visitors, daily, err := r.spanVisitors(ctx, p.ID, span)
	if err != nil {
		return failed(ctx, "read a traffic gap's visitors", err, slog.String("project_id", p.ID))
	}
	d.SetVisitorCount(visitors)
	d.SetAverageDailyVisitors(daily)
	return s.note(ctx, s.cfg.TrafficGaps, coreannotations.PugNoteWrite{
		ProjectID:  p.ID,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
		GroupKey:   gapKey,
		EndedAfter: blockStart(end, 1),
		Live:       live,
		Span:       span,
		Text:       gapText(d, span, p.Loc),
		Details:    d,
		Emoji:      gapEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_DATA,
	}, res)
}

// readGapCounts returns gapCounts for each of projectIDs with events in the 31
// blocks before end, gapReadProjects projects a read. A project the reads lack
// has zero blocks and no first events.
func (r reader) readGapCounts(ctx context.Context, projectIDs []string, end time.Time) (map[string]gapCounts, error) {
	out := make(map[string]gapCounts, len(projectIDs))
	for some := range slices.Chunk(projectIDs, gapReadProjects) {
		if err := r.addGapCounts(ctx, some, end, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// addGapCounts sets the counts of projectIDs in out, in one read.
func (r reader) addGapCounts(ctx context.Context, projectIDs []string, end time.Time, out map[string]gapCounts) error {
	n := len(gapCounts{}.blocks)
	query, args, err := chq.NewQuery().
		Select("project_id").
		// A half hour's block, by its start: block k holds the starts in
		// [end-(k+1)*24h, end-k*24h).
		SelectExpr("toInt64(intDiv(? - toUnixTimestamp(bucket) - 1, ?)) AS block", end.Unix(), int64(blockLen/time.Second)).
		Select("uniqMerge(uniq_state) AS visitors", "min(bucket) AS first", "max(bucket) AS last").
		From(rollup30m.Table).
		Where(totals(blockStart(end, n), end, chq.In("project_id", projectIDs))...).
		GroupBy("project_id", "block").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return fmt.Errorf("build the 24-hour blocks query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read 24-hour blocks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			projectID   string
			block       int64
			visitors    uint64
			first, last time.Time
		)
		if err := rows.Scan(&projectID, &block, &visitors, &first, &last); err != nil {
			return fmt.Errorf("scan a 24-hour block: %w", err)
		}
		c := out[projectID]
		// Block 30 only dates the first events.
		if block >= 0 && block < int64(n) {
			c.blocks[block] = int64(visitors)
		}
		if c.first.IsZero() || first.Before(c.first) {
			c.first = first
		}
		if last.After(c.last) {
			c.last = last
		}
		out[projectID] = c
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read 24-hour blocks: %w", err)
	}
	return nil
}

// busiestDay returns the most visitors the project had in any 24 hours that end on
// a half hour in (from, to], each counted once in them.
func (r reader) busiestDay(ctx context.Context, projectID string, from, to time.Time) (int64, error) {
	halfHours := chq.NewQuery().
		Select("toUnixTimestamp(bucket) AS start", "uniqMergeState(uniq_state) AS half_hour").
		From(rollup30m.Table).
		Where(totals(from.Add(halfHour-blockLen), to, chq.Eq("project_id", projectID))...).
		GroupBy("start")
	step, day := int64(halfHour/time.Second), int64(blockLen/time.Second)
	query, args, err := chq.NewQuery().
		With("half_hours", halfHours).
		// The days a half hour is in end from 30 minutes to 24 hours after it starts.
		SelectExpr("arrayJoin(range(start + ?, start + ? + 1, ?)) AS day_end", step, day, step).
		Select("uniqMerge(half_hour) AS visitors").
		From("half_hours").
		GroupBy("day_end").
		HavingExpr("day_end > ? AND day_end <= ?", from.Unix(), to.Unix()).
		OrderBy("visitors DESC").
		Limit(1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return 0, fmt.Errorf("build the busiest day query: %w", err)
	}
	var dayEnd, visitors uint64
	if _, err := r.top(ctx, query, args, &dayEnd, &visitors); err != nil {
		return 0, fmt.Errorf("read a project's busiest day: %w", err)
	}
	return int64(visitors), nil
}

// spanVisitors returns the project's visitors over span, each counted once, and
// the average of the visitors in each whole 24 hours of it, from its start.
// Someone who comes back on another day counts in both, as in the usual day.
func (r reader) spanVisitors(ctx context.Context, projectID string, span coreannotations.Span) (visitors int64, daily float64, err error) {
	days := chq.NewQuery().
		SelectExpr("intDiv(toUnixTimestamp(bucket) - ?, ?) AS day", span.Start.Unix(), int64(blockLen/time.Second)).
		Select("uniqMergeState(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(totals(span.Start, span.End, chq.Eq("project_id", projectID))...).
		GroupBy("day")
	whole := int64(span.End.Sub(span.Start) / blockLen)
	query, args, err := chq.NewQuery().
		With("days", days).
		Select("uniqMerge(visitors)").
		SelectExpr("sumIf(finalizeAggregation(visitors), day < ?)", whole).
		From("days").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return 0, 0, fmt.Errorf("build the span's visitors query: %w", err)
	}
	var once, byDay uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&once, &byDay); err != nil {
		return 0, 0, fmt.Errorf("read a span's visitors: %w", err)
	}
	return int64(once), float64(byDay) / float64(whole), nil
}
