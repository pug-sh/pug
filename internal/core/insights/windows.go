package insights

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// TimeWindow is the instants [From, To).
type TimeWindow struct{ From, To time.Time }

// SeriesValue is one series of a chart's breakdown, such as iOS of $os. An empty Value is the
// series of the events without the property.
type SeriesValue struct{ Property, Value string }

// ValueCount is how often a value came in the window a finding is about, and in its baseline
// windows, all of them together. Whole counts, so that a dimension's values add up to the event.
//
// On a chart of people it is how many had the value: in the window, and in each baseline window,
// those counts added up. One person can have several values, so a dimension's don't add up.
type ValueCount struct {
	Value           string
	Count, Baseline int64
}

// DimensionCounts is one property the event rollups break events down by. Moved are the values
// furthest from their baseline windows' mean, and Largest those with the most baseline events.
// Both put the first such value first, and equal ones in the order of their names. Standout are
// those furthest from moving as the chart did, the furthest first, and of equal ones first the
// one furthest from its baseline windows' mean, then by name.
type DimensionCounts struct {
	Property                 string
	Moved, Largest, Standout []ValueCount
}

// DayCount is an event's count on one day of the daily event rollup, whose days are the
// ClickHouse server's.
type DayCount struct {
	Day   TimeWindow
	Count int64
}

// MaxRawRows is the most rows one count of several windows may read from events where no rollup
// serves them, over all the windows together: five weeks of half a million events a day fit.
const MaxRawRows = 20_000_000

// maxRawRows is MaxRawRows, but for tests.
var maxRawRows = MaxRawRows

// ErrTooManyRows means a count would have read more than MaxRawRows events, so it read no more.
var ErrTooManyRows = errors.New("insights: too many events to read")

// windowRead is how a chart's request reads one window: from an event rollup, with the window's
// partial buckets from events, or, with no table, from events alone.
type windowRead struct {
	table  string
	window chq.Condition // the table's rows
	spans  []timeSpan    // what is read from events
}

// readWindows returns how e reads each of windows of the chart req asks for. Each goes through
// the router ExecuteQuery goes through, so a window's count is the number the chart shows for it,
// but where windows meet: the router reads an end a millisecond before the 30-minute grid as one
// on it, and such an end stops where another window starts, one of apart included, so an event at
// that instant counts in one window alone. apart are windows not read. raw reads every window
// from events even where a rollup serves the chart.
func (e *Executor) readWindows(req *insightsv1.QueryRequest, windows, apart []TimeWindow, raw bool, now time.Time) []windowRead {
	reads := make([]windowRead, len(windows))
	for i, w := range windows {
		r := proto.CloneOf(req)
		r.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(w.From), To: timestamppb.New(w.To)}.Build())
		r = e.rollup.queryWindow(r)
		if to := r.GetTimeRange().GetTo().AsTime(); to.After(w.To) {
			for _, o := range slices.Concat(windows, apart) {
				if !o.From.Before(w.To) && o.From.Before(to) {
					to = o.From
				}
			}
			r.GetTimeRange().SetTo(timestamppb.New(to))
		}
		if src, ok := eventRollupFor(r, now, e.rollup); ok && !raw {
			reads[i] = windowRead{table: src.table, window: src.window(r), spans: src.edges}
			continue
		}
		tr := r.GetTimeRange()
		reads[i] = windowRead{spans: []timeSpan{{tr.GetFrom().AsTime(), tr.GetTo().AsTime()}}}
	}
	return reads
}

// CountWindows counts the one event of req's chart in each of windows, in order, or the people who
// did it where the chart counts those: the numbers the chart shows for them, or for one series of
// its breakdown, but that an event where two windows meet counts in one alone. req's own time range
// and breakdowns are ignored. It fails with ErrTooManyRows past MaxRawRows.
func (e *Executor) CountWindows(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *SeriesValue, windows []TimeWindow, now time.Time) ([]int64, error) {
	if len(windows) == 0 {
		return nil, nil
	}
	sql, args, err := e.windowCountsQuery(projectID, req, series, windows, now)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "explain", false, err)
	}
	counts := make([]int64, len(windows))
	if err := e.ch.eachRow(ctx, "count windows", projectID, sql, args, func(rows driver.Rows) error {
		var w uint8
		var n int64
		if err := rows.Scan(&w, &n); err != nil {
			return err
		}
		counts[w] = n
		return nil
	}); err != nil {
		return nil, fmt.Errorf("CountWindows: %w", err)
	}
	return counts, nil
}

func (e *Executor) windowCountsQuery(projectID string, req *insightsv1.QueryRequest, series *SeriesValue, windows []TimeWindow, now time.Time) (string, []any, error) {
	dimName := totalDimName
	if series != nil {
		dimName = series.Property
		req = proto.CloneOf(req)
		req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: &series.Property}.Build()})
	}
	reads := e.readWindows(req, windows, nil, false, now)
	conds, err := windowConditions(req, projectID, series, reads)
	if err != nil {
		return "", nil, err
	}
	people := countsPeople(req)
	fromEvents := func(r windowRead) bool { return r.table == "" }
	if !slices.ContainsFunc(reads, func(r windowRead) bool { return !fromEvents(r) }) {
		return rawWindowCounts(projectID, reads, conds, people)
	}

	inRollup, inEvents, all := rollupCount+" AS c", "count() AS c", "sum(c)"
	if people {
		// States merge, so someone in a window's rollup and in its partial buckets counts once.
		inRollup, inEvents, all = "uniq_state AS c, "+rollupColumns, "uniqState(distinct_id) AS c, "+eventColumns, "uniqMerge(c)"
	}
	var branches []*chq.Query
	for i, read := range reads {
		if read.table != "" {
			branches = append(branches, chq.NewQuery().
				Select(windowIndex(i), inRollup).
				From(read.table).
				Where(
					chq.Eq("project_id", projectID),
					chq.Eq("dim_name", dimName),
					whenSeries(series, "dim_value"),
					rollupKind(req),
					read.window,
					rollupCookieless(req),
					botExclusionCond(excludeBots(req.GetSpec()), ""),
				))
		}
		if len(read.spans) > 0 {
			branches = append(branches, chq.NewQuery().
				Select(windowIndex(i), inEvents).
				From("events").
				Where(chq.Eq("project_id", projectID), edgeSpans(read.spans)).
				Where(conds...))
		}
	}
	q := chq.NewQuery().
		WithUnion("src", chq.UnionAll(branches...)).
		Select("w", "toInt64("+all+") AS n").
		From("src").
		GroupBy("w").
		WithQueryCache(analyticsCacheTTL)
	if people {
		q.Having(mixedAny)
	}
	if slices.ContainsFunc(reads, fromEvents) {
		q.WithMaxRowsToRead(maxRawRows)
	}
	return q.Build()
}

// rawWindowCounts counts windows that no rollup serves, as those of a chart with a filter. One read of events counts them
// side by side, since two windows can share events, and so holds the filter once and looks up its sessions once.
func rawWindowCounts(projectID string, reads []windowRead, conds []chq.Condition, people bool) (string, []any, error) {
	count := "toInt64(countIf(%s))"
	if people {
		count = "toInt64(uniqIf(distinct_id, %s))"
	}
	var args []any
	rows, counts, places := make([]windowRows, len(reads)), make([]string, len(reads)), make([]string, len(reads))
	for i, read := range reads {
		rows[i] = windowRows{i, edgeSpans(read.spans)}
		counts[i], places[i] = fmt.Sprintf(count, rows[i].cond.SQL()), strconv.Itoa(i)
		args = append(args, rows[i].cond.Args()...)
	}
	return chq.NewQuery().
		With("counted", chq.NewQuery().
			SelectExpr("["+strings.Join(counts, ", ")+"] AS counts", args...).
			From("events").
			Where(chq.Eq("project_id", projectID), inWindows(rows)).
			Where(conds...)).
		Select("w", "n").
		From("counted ARRAY JOIN [" + strings.Join(places, ", ") + "] AS w, counts AS n").
		WithQueryCache(analyticsCacheTTL).
		WithMaxRowsToRead(maxRawRows).
		Build()
}

// CountDimensions counts the event of req's chart, or the people who did it where the chart counts
// those, in selected and in baseline, by every property the event rollups hold. For each it returns
// the values that moved most, up to moved of them, those with the largest baseline, up to largest,
// and those furthest from moving as whole did, up to moved: from their baseline count times
// whole.Count / whole.Baseline, or from 0 when whole has no baseline. With whole the chart's counts
// in selected and in baseline, those are the values that moved least like the chart: one that
// stayed flat while the rest doubled can be in neither of the others. total comes from the same
// read, and all of a property's values add up to it, unless they are people. apart are the windows
// of the finding left out of baseline: none is read, but each bounds the others as in CountWindows,
// so a window reads the same events in both.
//
// Without a series, total is the chart's number. A series is read from events, and so counts an
// event stored twice only once when its rows have merged, where a rollup counts it twice:
// CountWindows has the series' own number.
//
// It fails with ErrTooManyRows past MaxRawRows.
func (e *Executor) CountDimensions(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *SeriesValue, selected TimeWindow, baseline, apart []TimeWindow, moved, largest int, whole ValueCount, now time.Time) (total ValueCount, dims []DimensionCounts, err error) {
	sql, args, err := e.dimensionCountsQuery(projectID, req, series, selected, baseline, apart, moved, largest, whole, now)
	if err != nil {
		return ValueCount{}, nil, buildQueryError(ctx, projectID, "explain", false, err)
	}
	if err := e.ch.eachRow(ctx, "count dimensions", projectID, sql, args, func(rows driver.Rows) error {
		var name string
		var all ValueCount
		var movedValues, largestValues, standoutValues []string
		var movedCounts, movedBases, largestCounts, largestBases, standoutCounts, standoutBases []int64
		if err := rows.Scan(&name, &all.Count, &all.Baseline,
			&movedValues, &movedCounts, &movedBases, &largestValues, &largestCounts, &largestBases,
			&standoutValues, &standoutCounts, &standoutBases); err != nil {
			return err
		}
		if name == totalDimName {
			total = all
			return nil
		}
		dims = append(dims, DimensionCounts{
			Property: name,
			Moved:    valueCounts(movedValues, movedCounts, movedBases),
			Largest:  valueCounts(largestValues, largestCounts, largestBases),
			Standout: valueCounts(standoutValues, standoutCounts, standoutBases),
		})
		return nil
	}); err != nil {
		return ValueCount{}, nil, fmt.Errorf("CountDimensions: %w", err)
	}
	slices.SortFunc(dims, func(a, b DimensionCounts) int {
		return slices.Index(materializedDims, a.Property) - slices.Index(materializedDims, b.Property)
	})
	return total, dims, nil
}

func valueCounts(values []string, counts, baselines []int64) []ValueCount {
	out := make([]ValueCount, len(values))
	for i, v := range values {
		out[i] = ValueCount{Value: v, Count: counts[i], Baseline: baselines[i]}
	}
	return out
}

func (e *Executor) dimensionCountsQuery(projectID string, req *insightsv1.QueryRequest, series *SeriesValue, selected TimeWindow, baseline, apart []TimeWindow, moved, largest int, whole ValueCount, now time.Time) (string, []any, error) {
	// A rollup's row holds one dimension, so none says how iOS's events split by country.
	windows := e.readWindows(req, slices.Concat([]TimeWindow{selected}, baseline), apart, series != nil, now)
	conds, err := windowConditions(req, projectID, series, windows)
	if err != nil {
		return "", nil, err
	}
	// One read of each table covers every window. It counts events side by side, by window: grouped by
	// window, it would keep each value five times over. People need that, as someone who came in two
	// weeks counts in both, but it holds only the windows a value is in.
	var table string
	var inTable, inEvents []windowRows
	raw := false
	for i, read := range windows {
		if read.table != "" {
			table = read.table
			inTable = append(inTable, windowRows{i, read.window})
		}
		raw = raw || read.table == ""
		if len(read.spans) > 0 {
			inEvents = append(inEvents, windowRows{i, edgeSpans(read.spans)})
		}
	}
	people := countsPeople(req)
	var reads []*chq.Query
	if len(inTable) > 0 {
		read := chq.NewQuery().Select("dim_name", "dim_value")
		if people {
			read = byWindow(read, inTable).Select("uniq_state AS u", rollupColumns)
		} else {
			read = splitBySelected(read, rollupCountIf, inTable).
				GroupBy("dim_name", "dim_value").
				Having("sel + base > 0") // rollupAny, of windows apart
		}
		reads = append(reads, read.
			From(table).
			Where(
				chq.Eq("project_id", projectID),
				rollupKind(req),
				inWindows(inTable),
				rollupCookieless(req),
				botExclusionCond(excludeBots(req.GetSpec()), ""),
			))
	}
	if len(inEvents) > 0 {
		read := chq.NewQuery().Select("dim.1 AS dim_name", "dim.2 AS dim_value")
		if people {
			read = byWindow(read, inEvents).Select("uniqState(distinct_id) AS u", eventColumns).GroupBy("dim_name", "dim_value", "w")
		} else {
			read = splitBySelected(read, "countIf(%s)", inEvents).GroupBy("dim_name", "dim_value")
		}
		reads = append(reads, read.
			From("events ARRAY JOIN "+rollup30m.DimTuples()+" AS dim").
			Where(chq.Eq("project_id", projectID), inWindows(inEvents)).
			Where(conds...))
	}
	q := chq.NewQuery()
	switch {
	case people:
		q.WithUnion("src", chq.UnionAll(reads...)).
			With("visits", chq.NewQuery().
				Select("dim_name", "dim_value", "w", "uniqMerge(u) AS n").
				From("src").
				GroupBy("dim_name", "dim_value", "w").
				Having(mixedAny)).
			With("counts", chq.NewQuery().
				Select("dim_name", "dim_value", "sumIf(n, w = 0) AS sel", "sum(n) - sel AS base").
				From("visits").
				GroupBy("dim_name", "dim_value"))
	case len(reads) == 1:
		q.With("counts", reads[0])
	default:
		q.WithUnion("src", chq.UnionAll(reads...)).With("counts", chq.NewQuery().
			Select("dim_name", "dim_value", "sum(src.sel) AS sel", "sum(src.base) AS base").
			From("src").
			GroupBy("dim_name", "dim_value"))
	}
	// Standout is ranked as a caller would rank it in Go, to the bit. The query divides the two
	// whole counts itself, as Go does, where their ratio sent as a decimal could be read an ulp
	// off, and each operation rounds on its own, as this does in Go:
	// float64(Count) - float64(float64(Baseline)*factor).
	c, b := whole.Count, whole.Baseline
	if b == 0 {
		c, b = 0, 1 // nothing to scale by
	}
	// The tuples sort by their parts in order: the rank, then the value. Standout's rank ties go to
	// the value that moved more, as a caller choosing one value of them does.
	n := max(len(baseline), 1)
	tops := chq.NewQuery().
		Select(
			"dim_name",
			"toInt64(sum(sel)) AS dim_sel",
			"toInt64(sum(base)) AS dim_base",
			fmt.Sprintf("groupArraySorted(%d)(tuple(-abs(sel - base / %d), dim_value, toInt64(sel), toInt64(base))) AS moved", moved, n),
			fmt.Sprintf("groupArraySorted(%d)(tuple(-toInt64(base), dim_value, toInt64(sel), toInt64(base))) AS largest", largest),
		).
		SelectExpr(fmt.Sprintf("groupArraySorted(%d)(tuple(-abs(sel - base * (? / ?)), -abs(sel - base / %d), dim_value, toInt64(sel), toInt64(base))) AS standout", moved, n), c, b).
		From("counts").
		GroupBy("dim_name")
	q.With("tops", tops).
		Select("dim_name", "dim_sel", "dim_base",
			"moved.2", "moved.3", "moved.4",
			"largest.2", "largest.3", "largest.4",
			"standout.3", "standout.4", "standout.5").
		From("tops").
		WithQueryCache(analyticsCacheTTL).
		WithSpillThreshold(insightsSpillThresholdBytes)
	if raw {
		q.WithMaxRowsToRead(maxRawRows)
	}
	return q.Build()
}

// windowRows are the rows of a table that one window reads, the window by its place in the request,
// where 0 is the selected one.
type windowRows struct {
	window int
	cond   chq.Condition
}

// inWindows keeps the rows of any of windows.
func inWindows(windows []windowRows) chq.Condition {
	conds := make([]chq.Condition, len(windows))
	for i, w := range windows {
		conds[i] = w.cond
	}
	return chq.Or(conds...)
}

// byWindow names the window each of a read's rows is in, as w. The read keeps the rows of windows
// alone, so a row in none of the others is in the last.
func byWindow(q *chq.Query, windows []windowRows) *chq.Query {
	last := len(windows) - 1
	if last == 0 {
		return q.Select(windowIndex(windows[0].window))
	}
	var expr strings.Builder
	var args []any
	for _, w := range windows[:last] {
		fmt.Fprintf(&expr, "%s, %d, ", w.cond.SQL(), w.window)
		args = append(args, w.cond.Args()...)
	}
	return q.SelectExpr(fmt.Sprintf("multiIf(%s%d) AS w", expr.String(), windows[last].window), args...)
}

// splitBySelected counts a read's rows by countIf, which has a place for a condition: as sel those
// of the selected window, and as base all the rest, each window on its own, so that a count that
// countIf holds at 0 takes nothing off another week's.
func splitBySelected(q *chq.Query, countIf string, windows []windowRows) *chq.Query {
	sel, base := []string{"0"}, []string{"0"} // a window can be in the other table alone
	var selArgs, baseArgs []any
	for _, w := range windows {
		count := fmt.Sprintf(countIf, w.cond.SQL())
		if w.window == 0 {
			sel, selArgs = append(sel, count), append(selArgs, w.cond.Args()...)
		} else {
			base, baseArgs = append(base, count), append(baseArgs, w.cond.Args()...)
		}
	}
	return q.
		SelectExpr(strings.Join(sel, " + ")+" AS sel", selArgs...).
		SelectExpr(strings.Join(base, " + ")+" AS base", baseArgs...)
}

// windowIndex names the window a branch reads by its place in the request.
func windowIndex(i int) string { return strconv.Itoa(i) + " AS w" }

// windowConditions are what reads of windows keep of the events in them, wherever they are: the
// chart's event and filters, its bot and cookieless settings, and its one series, by the expression
// the chart breaks events down by.
func windowConditions(req *insightsv1.QueryRequest, projectID string, series *SeriesValue, reads []windowRead) ([]chq.Condition, error) {
	var spans []chq.Span
	for _, read := range reads {
		for _, s := range read.spans {
			spans = append(spans, chq.Span{From: s.from, To: s.to})
		}
	}
	conds, err := eventConditions(req, projectID, spans...)
	if err != nil {
		return nil, err
	}
	if series != nil {
		conds = append(conds, whenSeries(series, chq.PropertyExpr(series.Property)))
	}
	return conds, nil
}

func whenSeries(series *SeriesValue, expr string) chq.Condition {
	if series == nil {
		return chq.Condition{}
	}
	return chq.Eq(expr, series.Value)
}

// rollupKind keeps the one event's rows of a rollup.
func rollupKind(req *insightsv1.QueryRequest) chq.Condition {
	return kindCond(req.GetSpec().GetEvents()[0])
}

// rollupCookieless leaves cookieless visitors' rows out of a rollup where req's chart counts people
// without them, as windowConditions does out of events.
func rollupCookieless(req *insightsv1.QueryRequest) chq.Condition {
	return chq.When(excludeCookielessForAgg(req.GetSpec(), aggregationType(req)), chq.Eq("cookieless", uint8(0)))
}

// countsPeople reports whether req's chart counts who did its event, not how often it happened.
func countsPeople(req *insightsv1.QueryRequest) bool {
	return aggregationType(req) == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
}

// Total returns the figure of req's chart over window as one number, the one its segmentation shows:
// a count, a sum, an average, another statistic or a percentage. ok is false for one of nothing that
// is no count or sum, which the segmentation answers with 0 as well. req's own time range is ignored.
// Its chart has one event or session metric, and no breakdowns.
func (e *Executor) Total(ctx context.Context, projectID string, req *insightsv1.QueryRequest, window TimeWindow, now time.Time) (value float64, ok bool, err error) {
	req = proto.CloneOf(req)
	req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(window.From), To: timestamppb.New(window.To)}.Build())
	req.SetGranularity(insightsv1.Granularity_GRANULARITY_DAY)
	req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
	resp, err := ExecuteQuery(ctx, e, projectID, req, now)
	if err != nil {
		return 0, false, err
	}
	value = resp.GetSegmentation().GetTotal()
	if value != 0 || AddsUp(req.GetSpec()) {
		return value, true, nil
	}
	if !countSamples(req.GetSpec()) {
		return 0, false, nil
	}
	if resp, err = ExecuteQuery(ctx, e, projectID, req, now); err != nil {
		return 0, false, err
	}
	return 0, resp.GetSegmentation().GetTotal() > 0, nil
}

// AddsUp reports whether a chart's figure is a count or a sum, whose 0 over nothing is a real one. An
// average, another statistic or a percentage of nothing is no figure.
func AddsUp(spec *insightsv1.InsightQuerySpec) bool {
	if spec.HasSession() {
		return spec.GetSession().GetMetric() == insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	}
	return startsAtZero(spec.GetEvents()[0].GetAggregation())
}

// startsAtZero reports whether agg over no events is a real 0.
func startsAtZero(agg insightsv1.AggregationType) bool {
	return slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED,
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT,
	}, agg)
}

// countSamples makes the chart of a statistic or a percentage count what that is of: the sessions, or
// the events whose property holds a finite number. It returns false for the times a person did an event,
// which are 0 only when nobody did.
func countSamples(spec *insightsv1.InsightQuerySpec) bool {
	if spec.HasSession() {
		spec.GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)
		return true
	}
	event := spec.GetEvents()[0]
	if event.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG {
		return false
	}
	aNumber := commonv1.PropertyFilter_builder{
		Property: proto.String(event.GetAggregationProperty()),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN.Enum(),
		Values:   []string{strconv.FormatFloat(-math.MaxFloat64, 'g', -1, 64), strconv.FormatFloat(math.MaxFloat64, 'g', -1, 64)},
	}.Build()
	if !event.HasEvent() {
		event.SetEvent(&commonv1.EventFilter{})
	}
	event.GetEvent().SetFilters(append(event.GetEvent().GetFilters(), aNumber))
	event.SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
	event.ClearAggregationProperty()
	return true
}

// DailyCounts returns kind's count on each day span touches that has any, oldest first, bots
// included. An empty kind counts every event.
func (e *Executor) DailyCounts(ctx context.Context, projectID, kind string, span TimeWindow) ([]DayCount, error) {
	sql, args, err := chq.NewQuery().
		Select("toDateTime(day) AS starts", "toDateTime(day + 1) AS ends", "toInt64("+rollupCount+") AS n").
		From(rollupTable).
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("dim_name", totalDimName),
			chq.When(kind != "", chq.Eq("kind", kind)),
			chq.RawCond("day >= toDate(fromUnixTimestamp(?))", span.From.Unix()),
			chq.Lt("toDateTime(day)", span.To), // not the day that starts as span ends
		).
		GroupBy("day").
		Having(rollupAny).
		OrderBy("day ASC").
		WithQueryCache(analyticsCacheTTL).
		Build()
	if err != nil {
		return nil, fmt.Errorf("DailyCounts: %w", err)
	}
	var days []DayCount
	if err := e.ch.eachRow(ctx, "count days", projectID, sql, args, func(rows driver.Rows) error {
		var d DayCount
		if err := rows.Scan(&d.Day.From, &d.Day.To, &d.Count); err != nil {
			return err
		}
		days = append(days, d)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("DailyCounts: %w", err)
	}
	return days, nil
}

// NewestEvent returns when the project's newest event happened, whatever its kind, and false
// when it has none. Nothing caps occur_time, so an event dated after now is a wrong clock's, and
// doesn't count.
func (e *Executor) NewestEvent(ctx context.Context, projectID string, now time.Time) (time.Time, bool, error) {
	sql, args, err := chq.NewQuery().
		Select("occur_time").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Lte("occur_time", now),
		).
		OrderBy("toStartOfMinute(occur_time) DESC", "occur_time DESC").
		Limit(1).
		DisableTopKDynamicFiltering().
		DisableReadInOrderBuffering().
		Build()
	if err != nil {
		return time.Time{}, false, fmt.Errorf("NewestEvent: %w", err)
	}
	var newest time.Time
	found := false
	if err := e.ch.eachRow(ctx, "find the newest event", projectID, sql, args, func(rows driver.Rows) error {
		found = true
		return rows.Scan(&newest)
	}); err != nil {
		return time.Time{}, false, fmt.Errorf("NewestEvent: %w", err)
	}
	return newest, found, nil
}
