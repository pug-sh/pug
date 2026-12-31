package insights

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// conversionLimit is how long somebody has from the first step to the last, or 0 for as long as the dates. Points need a
// limit: without one, somebody who starts on the last day has less time than somebody on the first, and the line falls.
// So if the request has none, they get one that fits the dates.
func conversionLimit(req *insightsv1.QueryRequest) time.Duration {
	limit := req.GetSpec().GetConversionWindow().AsDuration()
	if limit > 0 || !req.GetSpec().GetIncludePoints() {
		return limit
	}
	const day = 24 * time.Hour
	dates := req.GetTimeRange().GetTo().AsTime().Sub(req.GetTimeRange().GetFrom().AsTime())
	switch { // a day can have an hour more or less
	case dates <= 2*day+time.Hour:
		return time.Hour
	case dates < 14*day-time.Hour:
		return day
	}
	return 7 * day
}

// afterLastPlace is more than any place (see placesExpr), and what is left of it by 32 is no step's.
const afterLastPlace uint64 = 1<<64 - 32

// BuildFunnelPointsQuery returns SQL for a funnel's steps and its points (buildFunnelPoints).
func BuildFunnelPointsQuery(req *insightsv1.QueryRequest, projectID string, now time.Time) (FunnelQuery, error) {
	q, err := buildFunnelPoints(req, projectID, now)
	if err != nil {
		return FunnelQuery{}, err
	}
	sql, args, err := q.WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
	if err != nil {
		return FunnelQuery{}, fmt.Errorf("funnel points: %w", err)
	}
	return FunnelQuery{sql: sql, args: args, properties: breakdownProps(req.GetSpec().GetBreakdowns())}, nil
}

// buildFunnelPoints reads the events once for a funnel's steps and its points. A row has those who started in one
// bucket with the same values of the breakdowns, and how many of them took each step. The bucket 0 is the whole time
// range, for the steps. In the others, whoever finished took every step, and all else only the first.
//
// Somebody can start in several buckets, and windowFunnel only says how far their best start got. So this goes through
// their events once, from the last to the first, and notes for each when the steps that follow it are done.
func buildFunnelPoints(req *insightsv1.QueryRequest, projectID string, now time.Time) (*chq.Query, error) {
	scan, err := newFunnelScan(req, projectID, now)
	if err != nil {
		return nil, err
	}
	bucket, err := bucketExpr(req.GetGranularity(), "e.occur_time", req.GetTimezone())
	if err != nil {
		return nil, fmt.Errorf("funnel: %w", err)
	}
	stepExprs, stepArgs := scan.stepSQL()
	levelExpr, err := funnelLevelExpr(req, stepExprs, chq.Condition{}) // the scan leaves out the events of no try
	if err != nil {
		return nil, fmt.Errorf("funnel: %w", err)
	}

	steps, breakdowns := len(stepExprs), req.GetSpec().GetBreakdowns()
	places, placeArgs := "groupArrayArray(places)", []any(nil) // the places in levelExpr
	if !stepsCanShareEvent(req.GetSpec().GetEvents()) {
		// Whole seconds, since windowFunnel goes by them too.
		places, placeArgs = "groupArray("+placeExpr(stepExprs, req.GetTimeRange().GetFrom().AsTime(), time.Second)+")", stepArgs
	}
	part := "emptyArrayString()"
	if len(breakdowns) > 0 {
		values := make([]string, len(breakdowns))
		for i, bd := range breakdowns {
			values[i] = "toString(" + chq.PropertyExprAliased(bd.GetProperty(), "e") + ")"
		}
		part = "[" + strings.Join(values, ", ") + "]"
	}
	people := chq.NewQuery().
		Select(scan.key+" AS user_key").
		SelectExpr(levelExpr+" AS level", stepArgs...).
		SelectExpr(fmt.Sprintf("arrayPushBack(arraySort(%s), %d) AS path", places, afterLastPlace), placeArgs...).
		SelectExpr(fmt.Sprintf("arraySort(groupArrayIf((e.occur_time, toUnixTimestamp(%s), %s), %s)) AS starts", bucket, part, stepExprs[0]),
			scan.steps[0].Args()...).
		From(profiles.IdentityJoinedEvents()).
		Where(scan.where...).
		Where(scan.named).
		GroupBy("user_key")

	// When the last step is done after each place, then when that is so for the step before it, and so on.
	done := "path"
	for i := steps - 1; i > 0; i-- {
		done = fmt.Sprintf("arrayReverseFill((d, p) -> p %% 32 IN (0, %d), %s, path)", 31-i, done)
	}
	made := fmt.Sprintf("arrayMap((d, p) -> d < %d AND d - p <= %d, %s, path)", afterLastPlace, conversionPlaces(req), done)
	followed := chq.NewQuery().
		Select("level", "starts", fmt.Sprintf("arrayFilter((m, p) -> p %% 32 = 31, %s, path) AS made", made)).
		From("people").
		Where(chq.When(len(breakdowns) > 0, chq.RawCond("level > 0"))) // the others have no first step, and so no value

	// In a bucket somebody is under the value of their first start, and any start of it that makes it will do: the next
	// one that does, from the first on, is in the same bucket.
	next := "arrayReverseFill(b -> b != 0, arrayMap((b, m) -> b * m, starts.2, made))"
	entries := fmt.Sprintf("arrayConcat([(toUInt32(0), starts[1].3, level)], arrayFilter((s, before) -> s.1 != before, "+
		"arrayMap((s, next) -> (s.2, s.3, if(next = s.2, %d, 1)), starts, %s), arrayShiftRight(starts.2, 1)))", steps, next)
	totals := make([]string, steps)
	for i := range totals {
		totals[i] = fmt.Sprintf("countIf(entry.3 >= %d)", i+1)
	}
	parts := chq.NewQuery().
		Select("entry.1 AS bucket", "entry.2 AS part", "["+strings.Join(totals, ", ")+"] AS totals").
		From("followed ARRAY JOIN "+entries+" AS entry").
		GroupBy("bucket", "part")

	// As in largestParts, and last the values that nobody's very first start had, the ones with the most starts first.
	const first = "sumIf(totals[1], bucket = 0)"
	ranked := chq.NewQuery().
		Select("part", "groupArray((bucket, totals)) AS buckets",
			"row_number() OVER (ORDER BY "+first+" DESC, if("+first+" = 0, sum(totals[1]), 0) DESC, part ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn").
		From("parts").
		GroupBy("part")
	return profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("people", people).With("followed", followed).With("parts", parts).With("ranked", ranked).
		Select("b.1 AS bucket",
			fmt.Sprintf("if(rn <= %d, part, arrayMap(v -> '%s', part)) AS shown", effectiveBreakdownLimit(req.GetSpec().GetBreakdownLimit()), othersBucket),
			"sumForEach(b.2)").
		From("ranked ARRAY JOIN buckets AS b").
		GroupBy("bucket", "shown").
		OrderBy("shown", "bucket"), nil
}

// funnelPart is the points of those with the same values of the breakdowns.
type funnelPart struct {
	values []string
	points []*insightsv1.FunnelPoint
}

// queryFunnelPoints runs q, which BuildFunnelPointsQuery made of req. It returns the steps in QueryFunnel's order, and
// the points.
func (e *Executor) queryFunnelPoints(ctx context.Context, projectID string, req *insightsv1.QueryRequest, q FunnelQuery, now time.Time) ([]FunnelRow, []funnelPart, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, nil, fmt.Errorf("queryFunnelPoints: %w", err)
	}
	from, to := req.GetTimeRange().GetFrom().AsTime(), req.GetTimeRange().GetTo().AsTime()
	// Each bucket ends when the next one starts, and can rise until whoever started last in it has had all their time.
	buckets, rising := append(chartBuckets(req.GetGranularity(), from.In(loc), to), to), to
	for i := len(buckets) - 1; i > 0 && buckets[i].After(now.Add(-conversionLimit(req))); i-- {
		rising = buckets[i-1]
	}

	var counts []FunnelRow
	var parts []funnelPart
	if err := e.ch.eachRow(ctx, "query funnel points", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		var bucket uint32
		var values []string
		var totals []uint64
		if err := rows.Scan(&bucket, &values, &totals); err != nil {
			return err
		}
		if bucket == 0 {
			for i, total := range totals {
				kind := req.GetSpec().GetEvents()[i].GetEvent().GetKind()
				counts = append(counts, FunnelRow{StepIndex: int64(i), EventKind: kind, Breakdowns: values, Value: float64(total)})
			}
			return nil
		}
		if len(parts) == 0 || !slices.Equal(parts[len(parts)-1].values, values) {
			parts = append(parts, funnelPart{values: values})
		}
		start, part := time.Unix(int64(bucket), 0), &parts[len(parts)-1]
		part.points = append(part.points, insightsv1.FunnelPoint_builder{
			Time:           timestamppb.New(start),
			StartedCount:   proto.Int64(int64(totals[0])),
			ConvertedCount: proto.Int64(int64(totals[len(totals)-1])),
			StillCounting:  proto.Bool(!start.Before(rising)),
		}.Build())
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("queryFunnelPoints: %w", err)
	}
	return counts, parts, nil
}

// funnelByTryWithPoints runs both queries of a funnel by try over time: triesQ for its steps, as without points, and
// pointsQ.
func (e *Executor) funnelByTryWithPoints(ctx context.Context, projectID string, req *insightsv1.QueryRequest, triesQ FunnelTimingQuery, pointsQ FunnelQuery, now time.Time) (*insightsv1.FunnelResult, error) {
	var result *insightsv1.FunnelResult
	var parts []funnelPart
	eg, egCtx := e.group(ctx)
	eg.Go(func() (err error) {
		result, err = e.funnelByTry(egCtx, projectID, req, triesQ)
		return err
	})
	eg.Go(func() (err error) {
		if egCtx.Err() != nil {
			return egCtx.Err() // one at a time, the other can have failed already
		}
		_, parts, err = e.queryFunnelPoints(egCtx, projectID, req, pointsQ, now)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, queryFailed(err)
	}
	result.SetSeries(addPoints(result.GetSeries(), parts, req.GetSpec()))
	return result, nil
}

// addPoints puts each part's points on its series. A part that has none, since nobody's very first start had its
// values, gets one with nobody at its steps.
func addPoints(series []*insightsv1.FunnelSeries, parts []funnelPart, spec *insightsv1.InsightQuerySpec) []*insightsv1.FunnelSeries {
	properties := breakdownProps(spec.GetBreakdowns())
	valuesOf := func(s *insightsv1.FunnelSeries) []string {
		values := make([]string, len(properties))
		for i, property := range properties {
			values[i] = s.GetBreakdown()[property]
		}
		return values
	}
	byValues := make(map[string]*insightsv1.FunnelSeries, len(series))
	for _, s := range series {
		byValues[breakdownKey(valuesOf(s))] = s
	}
	for _, part := range parts {
		s := byValues[breakdownKey(part.values)]
		if s == nil {
			s = &insightsv1.FunnelSeries{}
			breakdown := make(map[string]string, len(properties))
			for i, property := range properties {
				breakdown[property] = part.values[i]
			}
			s.SetBreakdown(breakdown)
			steps := make([]*insightsv1.FunnelStep, len(spec.GetEvents()))
			for i, step := range spec.GetEvents() {
				steps[i] = insightsv1.FunnelStep_builder{EventKind: proto.String(step.GetEvent().GetKind()), Total: proto.Float64(0)}.Build()
			}
			s.SetSteps(steps)
			series = append(series, s)
		}
		s.SetPoints(part.points)
	}
	slices.SortStableFunc(series, func(a, b *insightsv1.FunnelSeries) int { return slices.Compare(valuesOf(a), valuesOf(b)) })
	return series
}
