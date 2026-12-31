package insights

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// maxTimedTries is how many tries a funnel times at most. There can be one for each event, far more than people. Those
// with the smallest hashes are as good as a random part, and the same one every time.
var maxTimedTries int64 = 100_000

// buildTries reads the events once for all that a funnel by try says, since most of its time goes into reading the
// property. A row has the tries that began with the same values of the breakdowns: how many took each step, the events
// of each step, those of them in no try, and with include_step_timing the places of the tries to time.
func buildTries(req *insightsv1.QueryRequest, projectID string, now time.Time) (*chq.Query, error) {
	scan, err := newFunnelScan(req, projectID, now)
	if err != nil {
		return nil, err
	}
	stepExprs, stepArgs := scan.stepSQL()
	levelExpr, err := funnelLevelExpr(req, stepExprs, scan.named)
	if err != nil {
		return nil, fmt.Errorf("funnel: %w", err)
	}
	totals := make([]string, len(stepExprs))
	for i := range totals {
		totals[i] = fmt.Sprintf("countIf(level >= %d)", i+1)
	}

	// The events of no try are the group 0, which is at no step.
	tries := chq.NewQuery().
		Select(fmt.Sprintf("if(%s, %s, 0) AS try", scan.named.SQL(), scan.key)).
		SelectExpr(levelExpr+" AS level", stepArgs...).
		SelectExpr("[countIf("+strings.Join(stepExprs, "), countIf(")+")] AS events", stepArgs...).
		From(profiles.IdentityJoinedEvents()).
		Where(scan.where...).
		GroupBy("try")
	parts := chq.NewQuery().
		Select("["+strings.Join(totals, ", ")+"] AS totals", "sumForEach(events) AS all_events", "sumForEachIf(events, try = 0) AS skipped_events").
		From("tries")
	ranked := chq.NewQuery().Select("totals", "all_events", "skipped_events").From("parts")
	q := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("tries", tries).With("parts", parts).With("ranked", ranked).
		Select("sumForEach(totals)", "sumForEach(all_events)", "sumForEach(skipped_events)").
		From("ranked")

	// As in largestParts, but a value that no try began with stays, for its events.
	limit, order := effectiveBreakdownLimit(req.GetSpec().GetBreakdownLimit()), []string{"totals[1] DESC"}
	for i, bd := range req.GetSpec().GetBreakdowns() {
		scan.selectBreakdown(tries, bd.GetProperty(), i)
		name, part := fmt.Sprintf("breakdown_%d", i), fmt.Sprintf("part_%d", i)
		parts.Select(name).GroupBy(name)
		ranked.Select(name)
		order = append(order, name)
		q.Select(fmt.Sprintf("if(rn <= %d, %s, '%s') AS %s", limit, name, othersBucket, part)).GroupBy(part).OrderBy(part)
	}
	ranked.Select("row_number() OVER (ORDER BY " + strings.Join(order, ", ") + " ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn")

	if req.GetSpec().GetIncludeStepTiming() {
		if stepsCanShareEvent(req.GetSpec().GetEvents()) {
			tries.Select(fmt.Sprintf("groupArrayArrayIf(places, %s) AS path", scan.named.SQL())) // the places in levelExpr
		} else {
			place := placeExpr(stepExprs, req.GetTimeRange().GetFrom().AsTime(), time.Millisecond)
			tries.SelectExpr(fmt.Sprintf("groupArrayIf(%s, %s) AS path", place, scan.named.SQL()), stepArgs...)
		}
		tries.Select("row_number() OVER (ORDER BY level < 2, try ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS nth")
		parts.Select(fmt.Sprintf("groupArrayIf(path, level >= 2 AND nth <= %d) AS timed", maxTimedTries))
		ranked.Select("timed")
		q.Select(fmt.Sprintf("groupArrayArrayIf(timed, rn <= %d)", limit))
	}
	return q, nil
}

// funnelByTry answers req, a funnel that counts tries, with q, which buildTries made of it.
func (e *Executor) funnelByTry(ctx context.Context, projectID string, req *insightsv1.QueryRequest, q FunnelTimingQuery) (*insightsv1.FunnelResult, error) {
	timing, err := newFunnelTiming(q.Kinds(), q.WindowSec(), q.NumBreakdowns())
	if err != nil {
		slog.ErrorContext(ctx, "funnel by try: invalid query", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return nil, queryFailed(err)
	}
	timed, split, from := req.GetSpec().GetIncludeStepTiming(), q.NumBreakdowns() > 0, req.GetTimeRange().GetFrom().AsTime()
	others := slices.Repeat([]string{othersBucket}, q.NumBreakdowns())
	var counts, times []FunnelRow
	events, skipped := make([]int64, len(q.Kinds())), make([]int64, len(q.Kinds()))
	if err := e.ch.eachRow(ctx, "query funnel by try", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		var ofAll, ofSkipped []uint64
		var paths [][]uint64
		totals, values := make([]uint64, len(q.Kinds())), make([]string, q.NumBreakdowns())
		dest := []any{&totals, &ofAll, &ofSkipped}
		for i := range values {
			dest = append(dest, &values[i])
		}
		if timed {
			dest = append(dest, &paths)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		for i, n := range ofAll {
			events[i] += int64(n)
		}
		for i, n := range ofSkipped {
			skipped[i] += int64(n)
		}
		if totals[0] == 0 && (split || slices.Equal(ofAll, ofSkipped)) {
			return nil // no try began with these values, or there is none at all
		}
		for i, kind := range q.Kinds() {
			counts = append(counts, FunnelRow{StepIndex: int64(i), EventKind: kind, Breakdowns: values, Value: float64(totals[i])})
		}
		if split && slices.Equal(values, others) {
			return nil // the rest has no times, and a value called "$others" is part of it
		}
		try := FunnelUserEvents{Breakdowns: values}
		for _, path := range paths {
			slices.Sort(path)
			try.Times, try.StepMatches = try.Times[:0], try.StepMatches[:0]
			for _, place := range path {
				at, step := placed(place, from)
				try.Times, try.StepMatches = append(try.Times, at), append(try.StepMatches, step)
			}
			if err := timing.add(try); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, queryFailed(err)
	}

	if timed {
		times = timing.rows()
	}
	rows := MergeFunnelCountsAndTiming(counts, times)
	scaleToAll(rows)
	series, err := GroupFunnelSeries(ctx, rows, q.Properties())
	if err != nil {
		return nil, queryFailed(err)
	}
	stepEvents := make([]*insightsv1.FunnelStepEvents, len(events))
	for i := range events {
		stepEvents[i] = insightsv1.FunnelStepEvents_builder{
			EventCount:        proto.Int64(events[i]),
			SkippedEventCount: proto.Int64(skipped[i]),
		}.Build()
	}
	return insightsv1.FunnelResult_builder{
		Series:         series,
		SameProperties: req.GetSpec().GetSameProperties(),
		StepEvents:     stepEvents,
	}.Build(), nil
}

// scaleToAll brings the distribution of each step's times up to all the tries that took it, since only a part of them
// may have been timed. It rounds the running sums, so that the counts add up to exactly that. A step that none of the
// timed ones took has no times.
func scaleToAll(rows []FunnelRow) {
	for i, row := range rows {
		if row.Timing == nil || row.Value == 0 {
			continue
		}
		var timed, before, scaledBefore int64
		for _, count := range row.Timing.Distribution {
			timed += count
		}
		if timed == 0 {
			rows[i].Timing = nil
			continue
		}
		for j, count := range row.Timing.Distribution {
			before += count
			scaled := int64(math.Round(row.Value * (float64(before) / float64(timed))))
			row.Timing.Distribution[j], scaledBefore = scaled-scaledBefore, scaled
		}
	}
}
