package insights

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// numericRollupTable is the 30-minute numeric property rollup (migration 021),
// which migration 022 builds (package rollup30m).
const numericRollupTable = rollup30m.NumericTable

// numericRollupFor returns the window split over which the numeric rollup
// serves a trends, segmentation or top K request, and false when it can't
// (numeric-rollup.md, section 5): with no filter group, every metric is a SUM,
// AVG, MIN or MAX of a custom property, counted over all traffic.
//   - Trends and segmentation read events named by kind alone, with no
//     breakdown, in a window and zone the 30-minute grid serves.
//     Segmentation's metric is the request's aggregation of the first event's
//     property, as raw events read it.
//   - Trends name each kind once: raw gives each event its own point in each
//     bucket, under its kind's one series, and ExecuteQuery's zero fill
//     (fillMultiEventTrendZeros) gives a bucket with no events one per kind.
//   - Top K ranks event kinds, over a scope of a kind alone, in any window
//     holding a whole bucket and in any zone: it has no time buckets.
func numericRollupFor(req *insightsv1.QueryRequest, now time.Time) (rollup30mSplit, bool) {
	spec := req.GetSpec()
	if len(spec.GetFilterGroups()) != 0 {
		return rollup30mSplit{}, false
	}
	if spec.GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
		tk := spec.GetTopK()
		if tk.GetDimension() != insightsv1.TopKQuery_DIMENSION_EVENT_KIND || len(tk.GetScope().GetFilters()) != 0 ||
			!numericRollupMetric(spec, topKMetric(tk), tk.GetMetricProperty()) {
			return rollup30mSplit{}, false
		}
		return splitRollup30m(req.GetTimeRange(), now)
	}
	events := spec.GetEvents()
	if len(spec.GetBreakdowns()) != 0 || len(events) == 0 {
		return rollup30mSplit{}, false
	}
	for _, ev := range events {
		if ev.GetEvent().GetKind() == "" || len(ev.GetEvent().GetFilters()) != 0 {
			return rollup30mSplit{}, false
		}
	}
	// Only trends and segmentation read events this way.
	//exhaustive:ignore
	switch spec.GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS:
		kinds := make(map[string]bool, len(events))
		for _, ev := range events {
			kind := ev.GetEvent().GetKind()
			if kinds[kind] || !numericRollupMetric(spec, ev.GetAggregation(), ev.GetAggregationProperty()) {
				return rollup30mSplit{}, false
			}
			kinds[kind] = true
		}
	case insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION:
		if !numericRollupMetric(spec, aggregationType(req), events[0].GetAggregationProperty()) {
			return rollup30mSplit{}, false
		}
	default:
		return rollup30mSplit{}, false
	}
	if !rollup30mWindowServes(req, now) {
		return rollup30mSplit{}, false
	}
	return splitRollup30m(req.GetTimeRange(), now)
}

// numericRollupMetric reports whether the numeric rollup holds agg of property:
// a SUM, AVG, MIN or MAX of a custom property, which holds no $, counted over
// all traffic. The rollup has no cookieless key, so a metric that leaves
// cookieless visitors out can't read it.
func numericRollupMetric(spec *insightsv1.InsightQuerySpec, agg insightsv1.AggregationType, property string) bool {
	if _, ok := numericRollupValue(agg, property); !ok {
		return false
	}
	return property != "" && !strings.Contains(property, "$") && !excludeCookielessForAgg(spec, agg)
}

// numericRollupValue returns the numeric rollup's read of agg over property,
// for a query over the event rows and property's rows (numeric-rollup.md,
// section 5), and false for an aggregation the rollup doesn't hold. Over the
// same events each read equals raw's aggregationExpr: an event row joins every
// group the events make, so a group whose events hold no value reads 0, as raw
// reads it.
func numericRollupValue(agg insightsv1.AggregationType, property string) (string, bool) {
	p := "property = " + sqlStringLiteral(property)
	switch agg {
	case insightsv1.AggregationType_AGGREGATION_TYPE_SUM:
		return "sumIf(value_sum, " + p + ")", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_AVG:
		return "if(sumIf(cnt, " + p + ") = 0, 0, sumIf(value_sum, " + p + ") / sumIf(cnt, " + p + "))", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_MIN:
		return "ifNull(minIfOrNull(value_min, " + p + "), 0)", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_MAX:
		return "ifNull(maxIfOrNull(value_max, " + p + "), 0)", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED,
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
		insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG:
	}
	return "", false
}

// numericTopKParts returns topKMetricPartsFor's metric read from the numeric
// rollup: the same ranking and merge over the same partials, each read from
// the event and property rows (numeric-rollup.md, section 5). A kind whose
// events hold no value gets a sum and count of 0 and a NULL MIN and MAX, which
// rank and merge as raw events' NULL sum and empty count do.
func numericTopKParts(tk *insightsv1.TopKQuery) (topKMetricParts, error) {
	parts, err := topKMetricPartsFor(tk, "")
	if err != nil {
		return topKMetricParts{}, err
	}
	p := "property = " + sqlStringLiteral(tk.GetMetricProperty())
	reads := map[string]string{
		"sum_num": "sumIf(value_sum, " + p + ")",
		"cnt_num": "sumIf(cnt, " + p + ")",
		"min_num": "minIfOrNull(value_min, " + p + ")",
		"max_num": "maxIfOrNull(value_max, " + p + ")",
	}
	partials := make([]topKPartial, len(parts.partials))
	for i, part := range parts.partials {
		expr, ok := reads[part.col]
		if !ok {
			return topKMetricParts{}, fmt.Errorf("the numeric rollup holds no %s partial", part.col)
		}
		partials[i] = topKPartial{expr: expr, col: part.col}
	}
	parts.partials = partials
	return parts, nil
}

// numericProperties keeps the event rows and property's rows.
func numericProperties(property string) chq.Condition {
	return chq.In("property", []string{rollup30m.EventRowProperty, property})
}

// numericRollupRows returns where a read of property finds its rows of split's
// window: the table and its window, or, when the window has edges, a CTE to
// declare as name, which needs no window of its own. The CTE unions the
// table's event and property rows of the window with the same rows of the
// edges, read from events through rollup30m.NumericEdgeColumns. The reader
// still keeps the kinds and the properties it reads.
func numericRollupRows(split rollup30mSplit, projectID, property, name string) (string, chq.Condition, *chq.UnionQuery) {
	window := chq.And(chq.Gte("bucket", split.bodyFrom), chq.Lt("bucket", split.bodyTo))
	if len(split.edges) == 0 {
		return numericRollupTable, window, nil
	}
	eventCols, valueCols, hasValue := rollup30m.NumericEdgeColumns(property)
	body := chq.NewQuery().
		Select(rollup30m.NumericColumns).
		From(numericRollupTable).
		Where(chq.Eq("project_id", projectID), numericProperties(property), window)
	eventRows := chq.NewQuery().
		Select(eventCols).
		From("events").
		Where(chq.Eq("project_id", projectID), edgeSpans(split.edges)).
		GroupBy(rollup30m.NumericKeys)
	valueRows := chq.NewQuery().
		Select(valueCols).
		From("events").
		Where(chq.Eq("project_id", projectID), edgeSpans(split.edges), chq.RawCond(hasValue)).
		GroupBy(rollup30m.NumericKeys)
	return name, chq.Condition{}, chq.UnionAll(body, eventRows, valueRows)
}

// buildTrendsFromNumericRollup builds a trends query against the numeric
// rollup, one branch per event over its own property's rows, as
// buildTrendsFromRollupSource builds one per event. A kind's buckets with no
// events have no row; ExecuteQuery fills them with fillMultiEventTrendZeros,
// as raw's single scan does. The caller must have checked numericRollupFor.
func buildTrendsFromNumericRollup(split rollup30mSplit, req *insightsv1.QueryRequest, projectID string) (TrendsQuery, error) {
	bucket, err := bucketExpr(req.GetGranularity(), "bucket", req.GetTimezone())
	if err != nil {
		return TrendsQuery{}, fmt.Errorf("trends numeric rollup: %w", err)
	}
	spec := req.GetSpec()
	events := spec.GetEvents()
	queries := make([]*chq.Query, len(events))
	for i, ev := range events {
		property := ev.GetAggregationProperty()
		value, ok := numericRollupValue(ev.GetAggregation(), property)
		if !ok {
			return TrendsQuery{}, fmt.Errorf("trends numeric rollup: events[%d]: unsupported aggregation %s", i, ev.GetAggregation())
		}
		from, window, rows := numericRollupRows(split, projectID, property, "numeric_src_"+strconv.Itoa(i))
		q := chq.NewQuery().
			Select(bucket+" AS t", "kind AS event_kind", value+" AS value").
			From(from).
			Where(
				chq.Eq("project_id", projectID),
				chq.Eq("kind", ev.GetEvent().GetKind()),
				numericProperties(property),
				window,
				botExclusionCond(excludeBots(spec), ""),
			).
			GroupBy("t", "event_kind")
		if rows != nil {
			// On its own branch, so each branch's args stay contiguous.
			q.WithUnion(from, rows)
		}
		queries[i] = q
	}
	sql, args, err := chq.UnionAll(queries...).OrderBy("t ASC", "event_kind ASC").WithQueryCache(analyticsCacheTTL).Build()
	if err != nil {
		return TrendsQuery{}, fmt.Errorf("trends numeric rollup: %w", err)
	}
	return TrendsQuery{sql: sql, args: args}, nil
}

// buildSegmentationFromNumericRollup builds a segmentation query against the
// numeric rollup: the request's aggregation of the first event's property over
// every event's kind, as raw events read it. The caller must have checked
// numericRollupFor.
func buildSegmentationFromNumericRollup(split rollup30mSplit, req *insightsv1.QueryRequest, projectID string) (ScalarQuery, error) {
	events := req.GetSpec().GetEvents()
	if len(events) == 0 {
		return ScalarQuery{}, errors.New("segmentation numeric rollup: no events")
	}
	property := events[0].GetAggregationProperty()
	value, ok := numericRollupValue(aggregationType(req), property)
	if !ok {
		return ScalarQuery{}, fmt.Errorf("segmentation numeric rollup: unsupported aggregation %s", aggregationType(req))
	}
	kinds := make([]chq.Condition, len(events))
	for i, ev := range events {
		kinds[i] = chq.Eq("kind", ev.GetEvent().GetKind())
	}
	from, window, rows := numericRollupRows(split, projectID, property, "numeric_src")
	q := chq.NewQuery()
	if rows != nil {
		q.WithUnion(from, rows)
	}
	sql, args, err := q.
		Select(value+" AS value").
		From(from).
		Where(
			chq.Eq("project_id", projectID),
			numericProperties(property),
			window,
			botExclusionCond(excludeBots(req.GetSpec()), ""),
			chq.Or(kinds...),
		).
		WithQueryCache(analyticsCacheTTL).
		Build()
	if err != nil {
		return ScalarQuery{}, fmt.Errorf("segmentation numeric rollup: %w", err)
	}
	return ScalarQuery{sql: sql, args: args}, nil
}

// buildTopKFromNumericRollup builds a top K of event kinds against the numeric
// rollup, ranked and split as buildTopKEvents ranks and splits events, so a tie
// at the limit breaks the same way, by kind ascending. The caller must have
// checked numericRollupFor.
func buildTopKFromNumericRollup(split rollup30mSplit, req *insightsv1.QueryRequest, projectID string) (TopKQuery, error) {
	tk := req.GetSpec().GetTopK()
	limit := int(tk.GetLimit())
	if limit == 0 {
		limit = defaultTopKLimit
	}
	property := tk.GetMetricProperty()
	scopeKind := tk.GetScope().GetKind()
	from, window, rows := numericRollupRows(split, projectID, property, "numeric_src")
	conds := []chq.Condition{
		chq.Eq("project_id", projectID),
		numericProperties(property),
		window,
		chq.When(scopeKind != "", chq.Eq("kind", scopeKind)),
		botExclusionCond(excludeBots(req.GetSpec()), ""),
	}
	q := chq.NewQuery()
	if rows != nil {
		q.WithUnion(from, rows)
	}
	if tk.GetOmitOthers() {
		// One aggregation with LIMIT, as buildTopKEvents omits $others.
		value, ok := numericRollupValue(topKMetric(tk), property)
		if !ok {
			return TopKQuery{}, fmt.Errorf("top k numeric rollup: unsupported metric %s", topKMetric(tk))
		}
		q = q.
			Select("kind AS dim_value", "0 AS is_others", value+" AS value").
			From(from).
			Where(conds...).
			GroupBy("dim_value").
			OrderBy("value DESC", "dim_value ASC").
			Limit(int64(limit))
	} else {
		parts, err := numericTopKParts(tk)
		if err != nil {
			return TopKQuery{}, fmt.Errorf("top k numeric rollup: %w", err)
		}
		scan := chq.NewQuery().From(from).Where(conds...)
		q = selectRankSplit(withRankedGroups(q, "per_value", scan, "kind", "dim_key", parts), "dim_key", parts, limit)
	}
	sql, args, err := q.WithQueryCache(analyticsCacheTTL).Build()
	if err != nil {
		return TopKQuery{}, fmt.Errorf("top k numeric rollup: %w", err)
	}
	return TopKQuery{sql: sql, args: args, limit: limit, dimension: tk.GetDimension()}, nil
}
