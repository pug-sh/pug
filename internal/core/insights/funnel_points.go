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

// FunnelPointsQuery is the compiled SQL for a funnel's steps and its points. Its rows aren't those of a FunnelQuery.
type FunnelPointsQuery struct{ FunnelQuery }

// BuildFunnelPointsQuery returns SQL for a funnel's steps and its points (buildFunnelPoints).
func BuildFunnelPointsQuery(req *insightsv1.QueryRequest, projectID string, now time.Time) (FunnelPointsQuery, error) {
	q, err := buildFunnelPoints(req, projectID, now)
	if err != nil {
		return FunnelPointsQuery{}, err
	}
	sql, args, err := q.WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
	if err != nil {
		return FunnelPointsQuery{}, fmt.Errorf("funnel points: %w", err)
	}
	return FunnelPointsQuery{FunnelQuery{sql: sql, args: args, properties: breakdownProps(req.GetSpec().GetBreakdowns())}}, nil
}

// buildFunnelPoints reads the events once for a funnel's steps and its points. A row has those who started in one
// bucket with the same values of the breakdowns, and how many of them took each step. The bucket 0 is the whole time
// range, for the steps. In the others, whoever finished took every step, and all else only the first.
//
// Somebody can start in several buckets, and windowFunnel only says how far their best start got. So this goes through
// their events once, from the last to the first, and notes for each when the steps that follow it are done.
//
// With a later breakdown_step, a bucket has whoever started in it and then got to that step. Whoever never got there is
// only in the bucket 0, with an empty array for the values.
func buildFunnelPoints(req *insightsv1.QueryRequest, projectID string, now time.Time) (*chq.Query, error) {
	scan, people, err := funnelRows(req, projectID, "user_key", now)
	if err != nil {
		return nil, err
	}
	bucket, err := bucketExpr(req.GetGranularity(), "e.occur_time", req.GetTimezone())
	if err != nil {
		return nil, fmt.Errorf("funnel: %w", err)
	}

	places, placeArgs := "places", []any(nil) // the ones that level goes by
	if !stepsCanShareEvent(req.GetSpec().GetEvents()) {
		// Whole seconds, since windowFunnel goes by them too.
		stepExprs, stepArgs := scan.stepSQL()
		places, placeArgs = "["+placeExpr(stepExprs, req.GetTimeRange().GetFrom().AsTime(), time.Second)+"]", stepArgs
	}
	var values, own []string // of an event, and of the person's very first start
	for i, bd := range req.GetSpec().GetBreakdowns() {
		values = append(values, "toString("+chq.PropertyExprAliased(bd.GetProperty(), "e")+")")
		own = append(own, fmt.Sprintf("toString(breakdown_%d)", i))
	}
	begun := "toUnixTimestamp(" + bucket + ")"
	switch {
	case scan.split == 1: // each start takes its values along, and of two at one moment the smaller ones count (selectFirstStep)
		begun = fmt.Sprintf("(%s, e.occur_time, [%s])", begun, strings.Join(values, ", "))
	case scan.split > 1: // so does each event of that step, and of two in one second the earlier one counts
		places = fmt.Sprintf("arrayMap(p -> (p, e.occur_time, if(p %% 32 = %d, [%s], emptyArrayString())), %s)",
			32-scan.split, strings.Join(values, ", "), places)
	}
	people.
		SelectExpr("arraySort(groupArrayArray("+places+")) AS path", placeArgs...).
		SelectExpr("arraySort(groupArrayIf("+begun+", "+scan.steps[0].SQL()+")) AS begun", scan.steps[0].Args()...).
		Where(scan.named) // or the events of no try would be one more

	// following is SQL for what the array of, with something for each place, has where a start gets to step, for each of
	// them. It looks for the last step after each place, then for the one before it, and so on.
	following := func(of string, step int) string {
		for i := step - 1; i > 0; i-- {
			of = fmt.Sprintf("arrayReverseFill((v, p) -> p %% 32 IN (0, %d), %s, places)", 31-i, of)
		}
		return fmt.Sprintf("arrayFilter((v, p) -> p %% 32 = 31, %s, places)", of)
	}
	// inTime is SQL for the bucket of the next start, from each one on, that gets to step within the limit. Any start of a
	// bucket will do, and if there is one, it is the next one from the bucket's first on.
	inTime := func(step int) string {
		return fmt.Sprintf("arrayReverseFill(b -> b != 0, arrayMap((b, p, d) -> if(d < %d AND d - p <= %d, b, 0), buckets, starts, %s))",
			afterLastPlace, conversionPlaces(req), following("places", step))
	}
	// The bucket of each start, and its values. The starts are in the same order as their places, but for those of one
	// moment, which share a bucket.
	buckets, parts := "begun", "arrayMap(b -> emptyArrayString(), begun)"
	path, part, there := "path", "["+strings.Join(own, ", ")+"]", "buckets"
	switch scan.split {
	case 0:
		part = "emptyArrayString()"
	case 1:
		buckets, parts = "begun.1", "begun.3"
	default:
		path, parts = "path.1", following("arrayPushBack(path.3, emptyArrayString())", scan.split)
		part, there = "if(before, emptyArrayString(), "+part+")", inTime(scan.split)
	}
	steps := len(scan.steps)
	followed := chq.NewQuery().
		Select("level", part+" AS first_part", buckets+" AS buckets", fmt.Sprintf("arrayPushBack(%s, %d) AS places", path, afterLastPlace)).
		Select(following("places", 1)+" AS starts", parts+" AS parts", inTime(steps)+" AS made", there+" AS there").
		From("people").
		Where(chq.When(scan.split > 0, chq.RawCond("level > 0"))) // the others have no first step, and so no value

	// In a bucket, somebody is under the values of their first start.
	entries := fmt.Sprintf("arrayConcat([(toUInt32(0), first_part, level)], arrayFilter((s, last, t) -> s.1 != last AND s.1 = t, "+
		"arrayMap((b, v, m) -> (b, v, if(m = b, %d, 1)), buckets, parts, made), arrayShiftRight(buckets, 1), there))", steps)
	totals := make([]string, steps)
	for i := range totals {
		totals[i] = fmt.Sprintf("countIf(entry.3 >= %d)", i+1)
	}
	counted := chq.NewQuery().
		Select("entry.1 AS bucket", "entry.2 AS part", "["+strings.Join(totals, ", ")+"] AS totals").
		From(fmt.Sprintf("followed ARRAY JOIN %s AS entry", entries)).
		GroupBy("bucket", "part")

	// As in largestParts, and last the values that nobody's very first start had, the ones with the most starts first.
	const first = "sumIf(totals[1], bucket = 0)"
	ranked := chq.NewQuery().
		Select("part", "groupArray((bucket, totals)) AS buckets",
			"row_number() OVER (ORDER BY empty(part), "+first+" DESC, if("+first+" = 0, sum(totals[1]), 0) DESC, part ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn").
		From("counted").
		GroupBy("part")
	return profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("people", people).With("followed", followed).With("counted", counted).With("ranked", ranked).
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
func (e *Executor) queryFunnelPoints(ctx context.Context, projectID string, req *insightsv1.QueryRequest, q FunnelPointsQuery, now time.Time) ([]FunnelRow, []funnelPart, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, nil, fmt.Errorf("queryFunnelPoints: %w", err)
	}
	from, to := req.GetTimeRange().GetFrom().AsTime(), req.GetTimeRange().GetTo().AsTime()
	// Each bucket ends when the next one starts, and can rise until whoever started last in it has had all their time, or
	// until conversionEnd reads no further.
	buckets, rising := append(chartBuckets(req.GetGranularity(), from.In(loc), to), to), to
	if now.Before(to.Add(maxAfterDates)) {
		for i := len(buckets) - 1; i > 0 && buckets[i].After(now.Add(-conversionLimit(req))); i-- {
			rising = buckets[i-1]
		}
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
			breakdowns := q.NumBreakdowns()
			before := len(values) < breakdowns
			if before {
				values = make([]string, breakdowns)
			}
			for i, total := range totals {
				kind := req.GetSpec().GetEvents()[i].GetEvent().GetKind()
				counts = append(counts, FunnelRow{StepIndex: int64(i), EventKind: kind, Breakdowns: values, Before: before, Value: float64(total)})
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
func (e *Executor) funnelByTryWithPoints(ctx context.Context, projectID string, req *insightsv1.QueryRequest, triesQ FunnelTimingQuery, pointsQ FunnelPointsQuery, now time.Time) (*insightsv1.FunnelResult, error) {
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
		if !s.GetBeforeBreakdownStep() {
			byValues[breakdownKey(valuesOf(s))] = s
		}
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
	slices.SortStableFunc(series, func(a, b *insightsv1.FunnelSeries) int {
		if a.GetBeforeBreakdownStep() != b.GetBeforeBreakdownStep() { // it stays the last one
			if a.GetBeforeBreakdownStep() {
				return 1
			}
			return -1
		}
		return slices.Compare(valuesOf(a), valuesOf(b))
	})
	return series
}
