package insights

import (
	"fmt"
	"slices"
	"strings"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// chartedMetric is one event of a trends chart, or the metric of a session chart.
type chartedMetric struct {
	parts  metricParts
	kind   string        // of its series; empty for an event of any kind
	byKind bool          // whether it has a series for each kind
	rows   metricPartial // how many events it is of
	total  bool          // whether each series has the metric over its whole range too
}

// buildTrendsWithTotals builds a trends chart that has a statistic in it, or a breakdown of numbers that
// don't add up, such as of people. Its series can't be put together from finished points, neither into
// "$others" nor into a total, so withTotals works all of them out from one read of events.
//
// Every event is a condition of its own, a column, and what several events ask of the same rows is
// asked once: four percentiles of one property share its values.
//
// Rows are grouped by kind for an event with a series per kind. Where another event has one series over
// every kind, each row comes twice: under its kind, and under none for that event.
func buildTrendsWithTotals(req *insightsv1.QueryRequest, projectID string, events []*insightsv1.EventQuery) (*chq.Query, error) {
	spec := req.GetSpec()
	bucket, err := bucketExpr(req.GetGranularity(), "occur_time", req.GetTimezone())
	if err != nil {
		return nil, fmt.Errorf("trends: %w", err)
	}
	topLevelFilterCond, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "", requested(req))
	if err != nil {
		return nil, fmt.Errorf("trends: %w", err)
	}

	from, seriesKind := "events", "kind AS series_kind"
	twice := slices.ContainsFunc(events, hasSeriesPerKind) && slices.ContainsFunc(events, combinesKinds)
	if twice {
		from, seriesKind = "events ARRAY JOIN [kind, ''] AS series_kind", "series_kind"
	}
	matched := chq.NewQuery().Select(bucket+" AS t", seriesKind, "distinct_id")
	for j, bd := range spec.GetBreakdowns() {
		matched.Select(fmt.Sprintf("%s AS breakdown_%d", chq.PropertyExpr(bd.GetProperty()), j))
	}
	metrics := make([]chartedMetric, len(events))
	sources := map[string]metricSource{} // by an event's condition and property
	var conds []string
	for i, ev := range events {
		agg := ev.GetAggregation()
		if agg == insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED {
			agg = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		}
		cond, err := buildEventCondition([]*insightsv1.EventQuery{ev}, projectID)
		if err != nil {
			return nil, fmt.Errorf("trends: events[%d]: %w", i, err)
		}
		// The cookieless exclusion is the event's own: a count beside it keeps all traffic.
		cond = chq.And(cond, cookielessExclusionCond(excludeCookielessForAgg(spec, agg), ""))
		if twice {
			copied := "series_kind != ''"
			if combinesKinds(ev) {
				copied = "series_kind = ''"
			}
			cond = chq.And(cond, chq.RawCond(copied))
		}
		if cond.IsZero() {
			cond = chq.RawCond("1") // an event of any kind
		}
		key := fmt.Sprintf("%s\x00%#v\x00%s", cond.SQL(), cond.Args(), ev.GetAggregationProperty())
		source, ok := sources[key]
		if !ok {
			suffix := fmt.Sprintf("_%d", len(sources))
			source = metricSource{text: "text" + suffix, person: "distinct_id", cond: "cond" + suffix, suffix: suffix}
			sources[key] = source
			conds = append(conds, source.cond)
			matched.SelectExpr(cond.SQL()+" AS "+source.cond, cond.Args()...)
			if property := ev.GetAggregationProperty(); property != "" {
				matched.Select(chq.PropertyExpr(property) + " AS " + source.text)
			}
		}

		var parts metricParts
		if isStatistic(agg) {
			parts, err = statisticParts(ev, source)
		} else {
			parts, err = metricPartsFor(agg, source)
		}
		if err != nil {
			return nil, fmt.Errorf("trends: events[%d]: %w", i, err)
		}
		if isAvgMinMax(agg) {
			// They weigh how many numbers they are of, as a statistic does. By their own number, a
			// value with a single high one would come first.
			numbers := source.partial("count", "toFloat64OrNull("+source.text+")", "cnt_num")
			parts.partials, parts.rankExpr = append(parts.partials, numbers), numbers.col
		}
		metrics[i] = chartedMetric{parts: parts, kind: ev.GetEvent().GetKind(), byKind: hasSeriesPerKind(ev), rows: source.count("cnt"), total: isStatistic(agg)}
	}
	matched.
		From(from).
		Where(
			chq.Eq("project_id", projectID),
			chq.Gte("occur_time", req.GetTimeRange().GetFrom().AsTime()),
			chq.Lt("occur_time", req.GetTimeRange().GetTo().AsTime()),
			botExclusionCond(excludeBots(spec), ""),
			topLevelFilterCond,
			chq.RawCond("("+strings.Join(conds, " OR ")+")"),
		)
	rankZeros := len(events) == 1 || canBeZero(events[0].GetAggregation())
	return withTotals(chq.NewQuery().With("matched", matched), "t", metrics, spec, rankZeros), nil
}

// buildSessionTrendsWithTotals builds a chart of a session metric that is an average or a rate, whose
// points don't add up either. It names the values with the most sessions: by the metric, those with a
// single session that bounced would come first.
func buildSessionTrendsWithTotals(req *insightsv1.QueryRequest, projectID string, parts metricParts) (*chq.Query, error) {
	bucket, err := bucketExpr(req.GetGranularity(), "start_time", req.GetTimezone())
	if err != nil {
		return nil, fmt.Errorf("session trends: %w", err)
	}
	sessions, err := buildSessionRowsCTE(req, projectID)
	if err != nil {
		return nil, fmt.Errorf("session trends: %w", err)
	}
	metric := chartedMetric{parts: parts, kind: sessionEventKind(req.GetSpec().GetSession()), total: true}
	return withTotals(chq.NewQuery().With("matched", sessions), bucket, []chartedMetric{metric}, req.GetSpec(), true), nil
}

// withTotals finishes the statement of a chart of metrics over the rows of q's CTE matched, which have
// the chart's breakdown columns, and bucket, an expression of its points' time. In a chain of steps
// that each name the one before once, as ClickHouse runs a CTE again wherever it is named:
//
//	cells:   the metrics' partials for each bucket and breakdown value
//	weighed: every cell with what the first metric weighs for its value over all buckets; in a chart
//	         of one event with a series per kind, over those of its kind
//	ranked:  every cell with its value's place by that weight
//	folded:  the metrics of every value within the limit, and of "$others", which is all the values
//	         behind it: for each bucket, and over the whole range where a metric has a total
//	outer:   a row for each metric
//
// As in a chart without totals, every event has a row wherever one of them has events, but in a chart
// with a series per kind only where it has some itself. With several events a value that weighs 0
// is never named, unless rankZeros. Its rows say in is_total which they are, and come in the order
// of the series: by kind, event and place.
func withTotals(q *chq.Query, bucket string, metrics []chartedMetric, spec *insightsv1.InsightQuerySpec, rankZeros bool) *chq.Query {
	byKind := slices.ContainsFunc(metrics, func(m chartedMetric) bool { return m.byKind })
	var values []string // the columns of a breakdown value
	for j := range spec.GetBreakdowns() {
		values = append(values, fmt.Sprintf("breakdown_%d", j))
	}
	group := values
	if byKind {
		group = append([]string{"series_kind"}, values...)
	}

	cells := chq.NewQuery().Select(bucket + " AS t").Select(group...).From("matched").GroupBy("t").GroupBy(group...)
	var seen []string
	for _, m := range metrics {
		partials := m.parts.partials
		if byKind {
			partials = append(slices.Clone(partials), m.rows)
		}
		for _, p := range partials {
			if !slices.Contains(seen, p.col) {
				seen = append(seen, p.col)
				cells.Select(p.expr + " AS " + p.col)
			}
		}
	}
	q.With("cells", cells)

	folded := chq.NewQuery().Select("t", "toUInt8(grouping(t)) AS is_total").From("cells")
	series := slices.Clone(group) // the columns that tell folded's series apart
	order := []string{"event_kind ASC", "event_index ASC"}
	if len(values) > 0 {
		perKind, rivals := "", values
		if byKind && len(metrics) == 1 {
			perKind, rivals = "PARTITION BY series_kind ", group
		}
		q.With("weighed", chq.NewQuery().
			Select("*", fmt.Sprintf("sum(%s) OVER (PARTITION BY %s) AS weight", metrics[0].parts.rankExpr, strings.Join(rivals, ", "))).
			From("cells"))
		// The frame changes no place but lets ClickHouse free each block once numbered. It must be a
		// RANGE: under ROWS no two rows are peers, and every cell of a value would get its own place.
		q.With("ranked", chq.NewQuery().
			Select("*", fmt.Sprintf("dense_rank() OVER (%sORDER BY weight DESC, %s RANGE BETWEEN CURRENT ROW AND CURRENT ROW) AS place",
				perKind, strings.Join(values, ", "))).
			From("weighed"))
		named := fmt.Sprintf("place <= %d", effectiveBreakdownLimit(spec.GetBreakdownLimit()))
		if !rankZeros {
			named += " AND weight > 0"
		}
		for j, v := range values {
			bucketed := fmt.Sprintf("bucket_%d", j)
			folded.Select(fmt.Sprintf("if(%s, %s, '%s') AS %s", named, v, othersBucket, bucketed))
			series[len(group)-len(values)+j] = bucketed
		}
		folded.Select("min(place) AS first_place").From("ranked")
		order = append(order, "first_place ASC")
	}

	var index, valueCases, rowCases []string
	for i, m := range metrics {
		folded.Select(fmt.Sprintf("%s AS value_%d", m.parts.mergeExpr, i))
		if byKind {
			folded.Select(fmt.Sprintf("sum(%s) AS rows_%d", m.rows.col, i))
		}
		total := 0
		if m.total {
			total = 1
		}
		index = append(index, fmt.Sprintf("SELECT %s, %s AS event_kind, %d AS has_total", eventIndexExpr(i), sqlStringLiteral(m.kind), total))
		valueCases = append(valueCases, fmt.Sprintf("WHEN %d THEN f.value_%d", i, i))
		rowCases = append(rowCases, fmt.Sprintf("WHEN %d THEN f.rows_%d", i, i))
	}
	if byKind {
		folded.Select("series_kind")
	}
	groups := strings.Join(append([]string{"t"}, series...), ", ")
	if slices.ContainsFunc(metrics, func(m chartedMetric) bool { return m.total }) {
		groups = fmt.Sprintf("GROUPING SETS ((%s), (%s))", groups, strings.Join(series, ", "))
	}
	folded.GroupBy(groups).Having("count() > 0") // the total of no breakdown is a row even over nothing

	eventKind := "m.event_kind"
	if byKind {
		eventKind = "f.series_kind"
	}
	q.With("folded", folded).Select("f.t AS t", "m.event_index AS event_index", eventKind+" AS event_kind")
	for j := range values {
		q.Select(fmt.Sprintf("f.bucket_%d AS breakdown_%d", j, j))
	}
	return q.
		Select("CASE m.event_index "+strings.Join(valueCases, " ")+" END AS value", "f.is_total AS is_total").
		From(fmt.Sprintf("folded f CROSS JOIN (%s) AS m", strings.Join(index, " UNION ALL "))).
		Where(
			chq.RawCond("f.is_total <= m.has_total"),
			chq.When(byKind, chq.RawCond("CASE m.event_index "+strings.Join(rowCases, " ")+" END > 0")),
		).
		OrderBy(append(order, "is_total ASC", "t ASC")...).
		WithStandardGrouping()
}
