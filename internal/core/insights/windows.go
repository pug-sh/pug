package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// TimeWindow is the instants [From, To).
type TimeWindow struct{ From, To time.Time }

// SeriesValue is one series of a chart's breakdown, such as iOS of $os. An empty Value is the
// series of the events without the property.
type SeriesValue struct{ Property, Value string }

// ValueCount is how often a value came in the window a finding is about, and in its baseline
// windows, all of them together. Whole counts, so that a dimension's values add up to the event.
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

// tooManyRows is ClickHouse's code for a query past its max_rows_to_read.
const tooManyRows = 158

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

// CountWindows counts the one event of req's chart in each of windows, in order: the numbers the
// chart shows for them, or for one series of its breakdown, but that an event where two windows
// meet counts in one alone. req's own time range and breakdowns are ignored. It fails with
// ErrTooManyRows past MaxRawRows.
func (e *Executor) CountWindows(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *SeriesValue, windows []TimeWindow, now time.Time) ([]int64, error) {
	if len(windows) == 0 {
		return nil, nil
	}
	sql, args, err := e.windowCountsQuery(projectID, req, series, windows, now)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "explain", false, err)
	}
	counts := make([]int64, len(windows))
	if err := e.eachRow(ctx, "count windows", projectID, sql, args, func(rows driver.Rows) error {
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
	conds, err := windowConditions(req, projectID, series)
	if err != nil {
		return "", nil, err
	}
	reads := e.readWindows(req, windows, nil, false, now)
	// A window read from events alone holds the query to maxRawRows. Its reads from events then
	// share the chart's events, filtered once, so the filter's SQL appears once however many
	// windows there are, and each read gets its own spans from ClickHouse, which pushes them into
	// it. Without such a window the chart has no filter, since a rollup serves none with one, and
	// each window's partial buckets keep their spans in their own read of events.
	raw := slices.ContainsFunc(reads, func(r windowRead) bool { return r.table == "" })
	var branches []*chq.Query
	for i, read := range reads {
		if read.table != "" {
			branches = append(branches, chq.NewQuery().
				Select(windowIndex(i), "sum(cnt) AS c").
				From(read.table).
				Where(
					chq.Eq("project_id", projectID),
					chq.Eq("dim_name", dimName),
					whenSeries(series, "dim_value"),
					rollupKind(req),
					read.window,
					botExclusionCond(excludeBots(req.GetSpec()), ""),
				))
		}
		switch {
		case len(read.spans) == 0:
		case raw:
			branches = append(branches, chq.NewQuery().
				Select(windowIndex(i), "count() AS c").
				From("filtered").
				Where(edgeSpans(read.spans)))
		default:
			branches = append(branches, chq.NewQuery().
				Select(windowIndex(i), "count() AS c").
				From("events").
				Where(chq.Eq("project_id", projectID), edgeSpans(read.spans)).
				Where(conds...))
		}
	}
	q := chq.NewQuery()
	if raw {
		q.With("filtered", chq.NewQuery().
			Select("occur_time").
			From("events").
			Where(chq.Eq("project_id", projectID)).
			Where(conds...))
	}
	q.WithUnion("src", chq.UnionAll(branches...)).
		Select("w", "toInt64(sum(c)) AS n").
		From("src").
		GroupBy("w").
		WithQueryCache(analyticsCacheTTL)
	if raw {
		q.WithMaxRowsToRead(maxRawRows)
	}
	return q.Build()
}

// CountDimensions counts the event of req's chart, in selected and in baseline, by every property
// the event rollups hold. For each it returns the values that moved most, up to moved of them,
// those with the most baseline events, up to largest, and those furthest from moving as whole
// did, up to moved: from their baseline count times whole.Count / whole.Baseline, or from 0 when
// whole has no baseline. With whole the chart's counts in selected and in baseline, those are the
// values that moved least like the chart: one that stayed flat while the rest doubled can be in
// neither of the others. All of a property's values add up to total, which comes from the same
// read. apart are the windows of the finding left out of baseline: none is read, but each bounds
// the others as in CountWindows, so a window reads the same events in both.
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
	if err := e.eachRow(ctx, "count dimensions", projectID, sql, args, func(rows driver.Rows) error {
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
	conds, err := windowConditions(req, projectID, series)
	if err != nil {
		return "", nil, err
	}
	// One read of each table covers every window, telling the selected one's rows from the rest:
	// an aggregation per window would keep each value five times over.
	var table string
	var inTable, inEvents, selectedInTable, selectedInEvents []chq.Condition
	raw := false
	// A rollup's row holds one dimension, so none says how iOS's events split by country.
	for i, read := range e.readWindows(req, slices.Concat([]TimeWindow{selected}, baseline), apart, series != nil, now) {
		if read.table != "" {
			table = read.table
			inTable = append(inTable, read.window)
		}
		raw = raw || read.table == ""
		if len(read.spans) > 0 {
			inEvents = append(inEvents, edgeSpans(read.spans))
		}
		if i == 0 {
			selectedInTable, selectedInEvents = slices.Clone(inTable), slices.Clone(inEvents)
		}
	}
	var reads []*chq.Query
	if len(inTable) > 0 {
		reads = append(reads, splitBySelected(chq.NewQuery(), "sumIf(cnt, %s)", "sum(cnt)", selectedInTable).
			Select("dim_name", "dim_value").
			From(table).
			Where(
				chq.Eq("project_id", projectID),
				rollupKind(req),
				chq.Or(inTable...),
				botExclusionCond(excludeBots(req.GetSpec()), ""),
			).
			GroupBy("dim_name", "dim_value"))
	}
	if len(inEvents) > 0 {
		reads = append(reads, splitBySelected(chq.NewQuery(), "countIf(%s)", "count()", selectedInEvents).
			Select("dim.1 AS dim_name", "dim.2 AS dim_value").
			From("events ARRAY JOIN "+rollup30m.DimTuples()+" AS dim").
			Where(chq.Eq("project_id", projectID), chq.Or(inEvents...)).
			Where(conds...).
			GroupBy("dim_name", "dim_value"))
	}
	q := chq.NewQuery()
	if len(reads) == 1 {
		q.With("counts", reads[0])
	} else {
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

// splitBySelected counts a read's rows twice: sel, those of the selected window, by selectedIf
// over its conditions, and base, all the rest of them.
func splitBySelected(q *chq.Query, selectedIf, all string, selected []chq.Condition) *chq.Query {
	in := chq.Or(selected...)
	if in.IsZero() {
		in = chq.RawCond("0") // the selected window is read from the other table
	}
	return q.
		SelectExpr(fmt.Sprintf(selectedIf, in.SQL())+" AS sel", in.Args()...).
		Select(all + " - sel AS base")
}

// windowIndex names the window a branch reads by its place in the request.
func windowIndex(i int) string { return strconv.Itoa(i) + " AS w" }

// windowConditions are what a read from events keeps of a window, wherever it is: the chart's
// event and filters, its bot and cookieless settings, and its one series, by the expression the
// chart breaks events down by.
func windowConditions(req *insightsv1.QueryRequest, projectID string, series *SeriesValue) ([]chq.Condition, error) {
	conds, err := eventConditions(req, projectID)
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

// rollupKind keeps the one event's rows of a rollup. A request that a rollup serves names it.
func rollupKind(req *insightsv1.QueryRequest) chq.Condition {
	return chq.Eq("kind", req.GetSpec().GetEvents()[0].GetEvent().GetKind())
}

// DailyCounts returns kind's count on each day span touches that has any, oldest first, bots
// included. An empty kind counts every event.
func (e *Executor) DailyCounts(ctx context.Context, projectID, kind string, span TimeWindow) ([]DayCount, error) {
	sql, args, err := chq.NewQuery().
		Select("toDateTime(day) AS starts", "toDateTime(day + 1) AS ends", "toInt64(sum(cnt)) AS n").
		From(rollupTable).
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("dim_name", totalDimName),
			chq.When(kind != "", chq.Eq("kind", kind)),
			chq.RawCond("day >= toDate(fromUnixTimestamp(?))", span.From.Unix()),
			chq.Lt("toDateTime(day)", span.To), // not the day that starts as span ends
		).
		GroupBy("day").
		OrderBy("day ASC").
		WithQueryCache(analyticsCacheTTL).
		Build()
	if err != nil {
		return nil, fmt.Errorf("DailyCounts: %w", err)
	}
	var days []DayCount
	if err := e.eachRow(ctx, "count days", projectID, sql, args, func(rows driver.Rows) error {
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
	if err := e.eachRow(ctx, "find the newest event", projectID, sql, args, func(rows driver.Rows) error {
		found = true
		return rows.Scan(&newest)
	}); err != nil {
		return time.Time{}, false, fmt.Errorf("NewestEvent: %w", err)
	}
	return newest, found, nil
}

// eachRow runs sql and hands scan each row of its answer. A query past its max_rows_to_read is
// ErrTooManyRows, which is the question's fault and not the server's.
func (e *Executor) eachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	fail := func(step string, err error) error {
		if ex, ok := errors.AsType[*clickhouse.Exception](err); ok && ex.Code == tooManyRows {
			slog.WarnContext(ctx, "a count would read too many events", slogx.Error(err), slog.String("project_id", projectID))
			return ErrTooManyRows
		}
		recordQueryError(ctx, "clickhouse: "+what+step+" failed", projectID, sql, len(args), err)
		return err
	}
	rows, err := e.ch.Query(ctx, sql, args...)
	if err != nil {
		return fail("", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.WarnContext(ctx, "error closing clickhouse rows", slogx.Error(err), slog.String("project_id", projectID))
		}
	}()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return fail(" scan", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fail(" iteration", err)
	}
	return nil
}
