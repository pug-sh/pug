package insights

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// maxTimedTries is how many tries a funnel times at most. There can be one for each event, far more than people.
var maxTimedTries int64 = 100_000

// buildTryTiming is buildFunnelWithTiming for a funnel by try: the events of each try that got past the first step. If
// there are more than maxTimedTries, the smallest hashes are as good as a random part, and the same one every time.
// Most tries with two events get that far, so it reads the events once, without a query that finds those tries before.
func buildTryTiming(req *insightsv1.QueryRequest, projectID string) (*chq.Query, error) {
	scan, err := newFunnelScan(req, projectID)
	if err != nil {
		return nil, err
	}
	stepExprs, stepArgs := scan.stepSQL()
	levelExpr, err := funnelLevelExpr(req, stepExprs)
	if err != nil {
		return nil, fmt.Errorf("funnel: %w", err)
	}

	tries := chq.NewQuery().
		Select(scan.key+" AS try").
		SelectExpr(levelExpr+" AS level", stepArgs...)
	if stepsCanShareEvent(req.GetSpec().GetEvents()) {
		times, stepMatches := placedEventsExprs(req.GetTimeRange().GetFrom().AsTime()) // of the places in levelExpr
		tries.Select(times+" AS times", stepMatches+" AS step_matches")
	} else {
		tries.Select("arraySort(groupArray(e.occur_time)) AS times").
			SelectExpr("arrayMap(x -> x.2, arraySort(arrayZip(groupArray(e.occur_time), groupArray(toInt64("+
				stepMatchExpr(stepExprs)+"))))) AS step_matches", stepArgs...)
	}
	q := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("tries", tries).
		Select("toString(try) AS user_key", "times", "step_matches")
	for i, bd := range req.GetSpec().GetBreakdowns() {
		scan.selectBreakdown(tries, bd.GetProperty(), i)
		q.Select(fmt.Sprintf("breakdown_%d", i))
	}
	tries.From(profiles.IdentityJoinedEvents()).
		Where(scan.where...).
		Where(scan.named).
		GroupBy("try").
		Having("level >= 2")
	return q.From("tries").OrderBy("try").Limit(maxTimedTries), nil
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

// stepEvents counts each step's events, and those of them that belong to no try.
func (e *Executor) stepEvents(ctx context.Context, projectID string, req *insightsv1.QueryRequest) ([]*insightsv1.FunnelStepEvents, error) {
	sql, args, err := stepEventsQuery(req, projectID)
	if err != nil {
		return nil, err
	}
	var all, skipped []int64
	if err := e.ch.eachRow(ctx, "query funnel step events", projectID, sql, args, func(rows driver.Rows) error {
		return rows.Scan(&all, &skipped)
	}); err != nil {
		return nil, err
	}
	steps := make([]*insightsv1.FunnelStepEvents, len(all))
	for i := range all {
		steps[i] = insightsv1.FunnelStepEvents_builder{
			EventCount:        proto.Int64(all[i]),
			SkippedEventCount: proto.Int64(skipped[i]),
		}.Build()
	}
	return steps, nil
}

func stepEventsQuery(req *insightsv1.QueryRequest, projectID string) (string, []any, error) {
	scan, err := newFunnelScan(req, projectID)
	if err != nil {
		return "", nil, err
	}
	stepExprs, stepArgs := scan.stepSQL()
	all, skipped := make([]string, len(stepExprs)), make([]string, len(stepExprs))
	for i, step := range stepExprs {
		all[i] = fmt.Sprintf("toInt64(countIf(%s))", step)
		skipped[i] = fmt.Sprintf("toInt64(countIf((%s) AND NOT (%s)))", step, scan.named.SQL())
	}
	return chq.NewQuery().
		SelectExpr("["+strings.Join(all, ", ")+"] AS all_events", stepArgs...).
		SelectExpr("["+strings.Join(skipped, ", ")+"] AS skipped_events", stepArgs...).
		From("events e").
		Where(scan.where...).
		WithQueryCache(analyticsCacheTTL).
		Build()
}
