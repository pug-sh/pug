package insights

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// rollupTable is the daily dimensional rollup populated by
// dashboard_event_rollup_daily_mv (migration 006; the newest restatement of
// its query, currently 012, is what defines it).
const rollupTable = "dashboard_event_rollup_daily"

// totalDimName is the synthetic dimension whose single empty-string value per
// (project, day, kind) carries the no-breakdown / segmentation totals.
const totalDimName = "$__total__"

// othersBucket is the breakdown value carrying everything outside a series' top
// N. Emitted by the rollup SQL and by applyTrendsTopN, read back by
// fillMultiEventTrendZeros; all three must agree.
const othersBucket = "$others"

// Event-rollup dimensions, grouped by the migration that introduced them.
// Each group freezes when its migration ships: it names exactly what that
// migration's ARRAY JOIN (and, for an extension, its DELETE + delta backfill)
// carries, so a dim may never move between groups and re-inserting an older
// group's dim would double its cnt (see 009's header). A future migration
// adds a group and extends the union below; it never appends to one of these.
var (
	// eventRollupDims006 are migration 006's originals (TestMigration006Frozen).
	eventRollupDims006 = []string{
		"$country", "$region", "$city",
		"$os", "$browser", "$device", "$platform",
		"$utmSource", "$utmMedium", "$utmCampaign",
	}
	// eventRollupDims009 are the web-analytics dims migration 009 added, and
	// exactly the set its DELETE + delta backfill INSERT may carry
	// (TestMigration009BackfillDeleteCoversNewDims).
	eventRollupDims009 = []string{
		"$pathname", "$hostname", "$referrerDomain", "$channel", "$locale",
		"$screenSize", "$utmTerm", "$utmContent", "$browserVersion", "$osVersion",
	}
)

// materializedDims are the auto-property breakdown dimensions backed by the
// rollup: the union of every applied migration's group, so it matches the
// newest MV restatement (currently 012's MODIFY QUERY; 011 and 012 added key
// columns, no dims) by construction rather than by a list restated a third
// time. TestMaterializedDimsMatchMigration checks the dim names against that
// MV; TestMigration012PromotedDimExprsMatch checks that every dim's value
// expression reads its promoted column.
var materializedDims = slices.Concat(eventRollupDims006, eventRollupDims009)

func isMaterializedDim(prop string) bool {
	return slices.Contains(materializedDims, prop)
}

// rollupAggExpr returns the rollup value expression for an aggregation, mirroring
// aggregationExpr's raw forms (count(*) / uniq(distinct_id) / per-user avg). ok is
// false for numeric property aggregations (SUM/AVG/MIN/MAX), which need raw
// per-event values the rollup does not store.
func rollupAggExpr(agg insightsv1.AggregationType) (string, bool) {
	// A metric the rollup cannot serve falls back to the raw builder.
	//exhaustive:ignore
	switch agg {
	case insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED:
		return "toFloat64(sum(cnt))", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS:
		return "toFloat64(uniqMerge(uniq_state))", true
	case insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG:
		return "if(uniqMerge(uniq_state) = 0, 0, toFloat64(sum(cnt)) / toFloat64(uniqMerge(uniq_state)))", true
	default: // SUM, AVG, MIN, MAX
		return "", false
	}
}

// canUseEventRollup reports whether a trends/segmentation query can be served from
// the dimensional rollup. Conservative by construction: anything it rejects falls
// back to the raw-events builders with identical results.
//
// Accepted accuracy caveat for the rollup-served path: TOTAL and PER_USER_AVG can
// over-count relative to the raw builders under duplicate event delivery. The
// events table is ReplacingMergeTree keyed on (project_id, toStartOfMinute(occur_time),
// kind, event_id) and collapses retries/redeliveries on merge; the incremental MV
// (migration 006) sums count() into a key WITHOUT event_id, so a duplicate insert
// is retained permanently. The drift equals the pipeline's redelivery rate
// (monotonic, never self-correcting). UNIQUE_USERS is immune
// (uniqState on distinct_id is idempotent). This is an accepted, bounded
// inaccuracy for dashboard visualization (see docs/architecture/clickhouse.md);
// pinned by TestIntegration/rollup_duplicate_overcount_documented.
func canUseEventRollup(spec *insightsv1.InsightQuerySpec, gran insightsv1.Granularity) bool {
	// A granularity finer than the day-keyed rollup falls back to raw.
	//exhaustive:ignore
	switch gran {
	case insightsv1.Granularity_GRANULARITY_DAY,
		insightsv1.Granularity_GRANULARITY_WEEK,
		insightsv1.Granularity_GRANULARITY_MONTH:
	default:
		return false
	}
	return eventRollupSpec(spec)
}

// eventRollupSpec reports whether a trends or segmentation spec reads only what
// an event rollup keeps: no filters, at most one materialized breakdown, and a
// count or visitor metric per event kind. The granularity is each rollup's own check.
func eventRollupSpec(spec *insightsv1.InsightQuerySpec) bool {
	// An insight type the rollup cannot serve falls back to the raw builder.
	//exhaustive:ignore
	switch spec.GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
		insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION:
	default:
		return false
	}

	if len(spec.GetFilterGroups()) != 0 {
		return false
	}

	bds := spec.GetBreakdowns()
	if len(bds) > 1 {
		return false
	}
	if len(bds) == 1 && !isMaterializedDim(bds[0].GetProperty()) {
		return false
	}

	events := spec.GetEvents()
	if len(events) == 0 {
		return false
	}
	for _, ev := range events {
		if ev.GetEvent().GetKind() == "" {
			return false
		}
		if len(ev.GetEvent().GetFilters()) != 0 {
			return false
		}
		if _, ok := rollupAggExpr(ev.GetAggregation()); !ok {
			return false
		}
	}
	return true
}

// rollupDayBounds converts the request's [from, to) instant window to the
// inclusive whole-day bounds the rollup is keyed on. `to` is exclusive, so the
// last included day is the day of (to - 1ns). Formatted YYYY-MM-DD for comparison
// against the Date column.
func rollupDayBounds(req *insightsv1.QueryRequest) (string, string) {
	from := req.GetTimeRange().GetFrom().AsTime().UTC()
	toIncl := req.GetTimeRange().GetTo().AsTime().Add(-time.Nanosecond).UTC()
	const layout = "2006-01-02"
	return from.Format(layout), toIncl.Format(layout)
}

// startOfDayUTC truncates t to midnight UTC.
func startOfDayUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// rollupWindowAligned reports whether [from, to) maps onto whole rollup days with
// no partial-day truncation, so the day-keyed rollup returns the same event set as
// the raw instant filter (occur_time >= from AND occur_time < to).
//
// `from` must be midnight UTC: a mid-day `from` strands the events before it on the
// day the rollup would include in full. `to` is fine when it is midnight UTC, or
// when it is now/future: the rollup widens the final day to its end, but that
// trailing slice lies at/after `now` and holds no events. A past, mid-day `to` (e.g.
// a "same time on a prior day" comparison) strands real events on the excluded side,
// so it is rejected and the query falls back to the raw builders. Without this guard
// the rollup silently over-counts the partial boundary days. `now` is the
// request's reference time, threaded so a live preset's `to == now` is treated as
// aligned rather than rejected by sub-second skew.
func rollupWindowAligned(tr *commonv1.TimeRange, now time.Time) bool {
	from := tr.GetFrom().AsTime().UTC()
	to := tr.GetTo().AsTime().UTC()
	if !from.Equal(startOfDayUTC(from)) {
		return false
	}
	if to.Equal(startOfDayUTC(to)) {
		return true
	}
	return !to.Before(now)
}

// rollupSource is one event rollup table and how a request reads it: the rows
// of its window, and its time bucket at the request's granularity. The rollup
// builders are shared, so the daily and 30-minute tables answer alike.
type rollupSource struct {
	table  string
	window func(req *insightsv1.QueryRequest) chq.Condition
	bucket func(req *insightsv1.QueryRequest) (string, error)
	// edges are the window's partial buckets, which the table can't serve. A
	// builder reads rows (below) rather than the table.
	edges []timeSpan
}

// rows returns where a builder reads one dimension's rows of req's window: the
// table and its window, or, when the window has edges, a CTE to declare as
// name that unions the table's window with the edges read from events, and
// needs no window of its own. An edge row comes from rollup30m.DimColumns, the
// expressions the view runs, so it has the table's columns and values.
func (s rollupSource) rows(req *insightsv1.QueryRequest, projectID, dimName, name string) (string, chq.Condition, *chq.UnionQuery, error) {
	if len(s.edges) == 0 {
		return s.table, s.window(req), nil, nil
	}
	cols, ok := rollup30m.DimColumns(dimName)
	if !ok {
		return "", chq.Condition{}, nil, fmt.Errorf("rollup edges: %s is not a rollup dimension", dimName)
	}
	body := chq.NewQuery().
		Select(rollup30m.Columns).
		From(s.table).
		Where(chq.Eq("project_id", projectID), chq.Eq("dim_name", dimName), s.window(req))
	edges := chq.NewQuery().
		Select(cols).
		From("events").
		Where(chq.Eq("project_id", projectID), edgeSpans(s.edges)).
		GroupBy(rollup30m.Keys)
	return name, chq.Condition{}, chq.UnionAll(body, edges), nil
}

// edgeSpans keeps the events of a window's partial buckets, edges.
func edgeSpans(edges []timeSpan) chq.Condition {
	spans := make([]chq.Condition, len(edges))
	for i, e := range edges {
		spans[i] = chq.And(chq.Gte("occur_time", e.from), chq.Lt("occur_time", e.to))
	}
	return chq.Or(spans...)
}

// dailyRollup reads dashboard_event_rollup_daily, whose day is the server's local
// date, bucketed zone-less: it serves only "" and "UTC", and only on a UTC server
// are those UTC days.
var dailyRollup = rollupSource{
	table: rollupTable,
	window: func(req *insightsv1.QueryRequest) chq.Condition {
		fromDay, toDay := rollupDayBounds(req)
		return chq.And(chq.Gte("day", fromDay), chq.Lte("day", toDay))
	},
	bucket: func(req *insightsv1.QueryRequest) (string, error) {
		granFn, err := granularityFunc(req.GetGranularity())
		if err != nil {
			return "", err
		}
		// The same granularity function the raw path uses, over toDateTime(day),
		// so week/month boundaries are byte-identical.
		return fmt.Sprintf("%s(toDateTime(day))", granFn), nil
	},
}

// rollup30mSource reads dashboard_event_rollup_30m, whose bucket is a UTC
// instant, over split's whole buckets, and its partial buckets from events. It
// buckets through bucketExpr, the raw path's own expression, in the request's
// zone. An edge row carries the bucket its events fall in, which lies in the
// same local hour, day, week and month as they do in every zone the route
// admits.
func rollup30mSource(split rollup30mSplit) rollupSource {
	return rollupSource{
		table: rollup30mTable,
		window: func(*insightsv1.QueryRequest) chq.Condition {
			return chq.And(chq.Gte("bucket", split.bodyFrom), chq.Lt("bucket", split.bodyTo))
		},
		bucket: func(req *insightsv1.QueryRequest) (string, error) {
			return bucketExpr(req.GetGranularity(), "bucket", req.GetTimezone())
		},
		edges: split.edges,
	}
}

// ceil30m rounds t up to a 30-minute UTC boundary.
func ceil30m(t time.Time) time.Time {
	t = t.UTC()
	if c := t.Truncate(rollup30mGrain); !c.Equal(t) {
		return c.Add(rollup30mGrain)
	}
	return t
}

// rollupBreakdownLimit mirrors the default top-N of 10 used by effectiveBreakdownLimit.
func rollupBreakdownLimit(limit int32) int64 {
	if limit == 0 {
		return 10
	}
	return int64(limit)
}

// buildTrendsFromRollup builds a trends query against the dimensional rollup.
// Breakdown top-N bucketing happens in SQL (a per-event top_vals_<i> CTE +
// $others); the returned TrendsQuery carries breakdownLimit=0 so GroupSeries does
// not re-bucket. Because the SQL is then the sole arbiter of top-N membership, it
// must reproduce applyTrendsTopN exactly; see the top_grain_<i>/top_vals_<i>
// construction for the three axes that have to match. Caller must have checked
// canUseEventRollup.
func buildTrendsFromRollup(req *insightsv1.QueryRequest, projectID string) (TrendsQuery, error) {
	return buildTrendsFromRollupSource(dailyRollup, req, projectID)
}

// buildTrendsFromRollupSource is buildTrendsFromRollup over either rollup table.
func buildTrendsFromRollupSource(src rollupSource, req *insightsv1.QueryRequest, projectID string) (TrendsQuery, error) {
	// Named bucketSQL, not bucketExpr, to avoid shadowing the package-level helper.
	bucketSQL, err := src.bucket(req)
	if err != nil {
		return TrendsQuery{}, fmt.Errorf("trends rollup: %w", err)
	}

	spec := req.GetSpec()
	bds := spec.GetBreakdowns()
	events := spec.GetEvents()

	dimName := totalDimName
	if len(bds) == 1 {
		dimName = bds[0].GetProperty()
	}

	// Each branch reads its rows from its own CTE when the window has edges, so
	// its args stay contiguous, as with its breakdown CTEs (below).
	froms := make([]string, len(events))
	windows := make([]chq.Condition, len(events))
	srcCTEs := make([]*chq.UnionQuery, len(events))
	for i := range events {
		froms[i], windows[i], srcCTEs[i], err = src.rows(req, projectID, dimName, "rollup_src_"+strconv.Itoa(i))
		if err != nil {
			return TrendsQuery{}, fmt.Errorf("trends rollup: %w", err)
		}
	}

	// Resolve every event's value expression up front: the breakdown ranking CTE
	// and the event's own SELECT must agree on the metric, so neither is built
	// before an unsupported aggregation has been rejected.
	aggExprs := make([]string, len(events))
	for i, ev := range events {
		expr, ok := rollupAggExpr(ev.GetAggregation())
		if !ok {
			return TrendsQuery{}, fmt.Errorf("trends rollup: events[%d]: unsupported aggregation %s", i, ev.GetAggregation())
		}
		aggExprs[i] = expr
	}

	// Breakdown top-N is bucketed in SQL, with TWO CTEs PER EVENT, because the raw
	// path it must match (applyTrendsTopN) ranks per event kind, by the SUM OF THAT
	// EVENT'S PER-BUCKET VALUES, over the population that event's metric counts. A
	// single shared window-wide CTE cannot express any of the three, and diverged
	// on all three:
	//
	//   scope      one global top-N over OR'd kinds, not per-kind
	//   population events[0]'s cookieless predicate applied to every branch, so
	//              reordering `events` changed which values the top-N named
	//   metric     first sum(cnt) (raw event volume), so a UNIQUE_USERS series
	//              ranked its breakdown by page views; then the event's own metric
	//              but evaluated ONCE OVER THE WHOLE WINDOW, which still differs
	//              from raw whenever the metric is not additive across buckets
	//
	// That last one is why the grain CTE exists. applyTrendsTopN accumulates
	// `entry.total += r.Value` bucket by bucket, so for UNIQUE_USERS it ranks by
	// the sum of daily uniques, NOT the window-wide unique, which is smaller
	// whenever a user is active on more than one day. Ranking a two-day US
	// (u1,u2 both days: raw 4, window 2) against a one-day GB (g1,g2,g3: raw 3,
	// window 3) inverts the order and the two paths name opposite values.
	// So: aggregate at the query's own bucket grain first, then sum those.
	// TOTAL is additive and unaffected; UNIQUE_USERS and PER_USER_AVG are not.
	// Pinned by TestIntegration/rollup_parity_trends_multiday_unique_users_top_n.
	//
	// Each branch declares and references only its own CTEs. ClickHouse does scope
	// a leading WITH across the whole UNION ALL, but keeping the declarations on
	// the branch that uses them also keeps each branch's positional args contiguous.
	topGrainNames := make([]string, len(events))
	topGrains := make([]*chq.Query, len(events))
	topValNames := make([]string, len(events))
	topVals := make([]*chq.Query, len(events))
	if len(bds) == 1 {
		for i, ev := range events {
			topGrainNames[i] = "top_grain_" + strconv.Itoa(i)
			topGrains[i] = chq.NewQuery().
				Select("dim_value", bucketSQL+" AS t", aggExprs[i]+" AS v").
				From(froms[i]).
				Where(
					chq.Eq("project_id", projectID),
					chq.Eq("dim_name", dimName),
					chq.Eq("kind", ev.GetEvent().GetKind()),
					windows[i],
					// Rank over the same population THIS event's metric counts.
					chq.When(excludeCookielessForAgg(spec, ev.GetAggregation()), chq.Eq("cookieless", uint8(0))),
					botExclusionCond(excludeBots(spec), ""),
				).
				GroupBy("dim_value", "t")

			topValNames[i] = "top_vals_" + strconv.Itoa(i)
			topVals[i] = chq.NewQuery().
				Select("dim_value").
				From(topGrainNames[i]).
				GroupBy("dim_value").
				// Sum the per-bucket values, tie-broken on dim_value ascending, so
				// top-N membership and $others bucketing equal applyTrendsTopN's.
				OrderBy("sum(v) DESC", "dim_value ASC").
				Limit(rollupBreakdownLimit(spec.GetBreakdownLimit()))
		}
	}

	queries := make([]*chq.Query, 0, len(events))
	for i, ev := range events {
		selectExprs := []string{
			bucketSQL + " AS t",
			"kind AS event_kind",
		}
		if len(bds) == 1 {
			selectExprs = append(selectExprs,
				"if(dim_value IN (SELECT dim_value FROM "+topValNames[i]+"), dim_value, '"+othersBucket+"') AS breakdown_0")
		}
		selectExprs = append(selectExprs, aggExprs[i]+" AS value")

		q := chq.NewQuery().
			Select(selectExprs...).
			From(froms[i]).
			Where(
				chq.Eq("project_id", projectID),
				chq.Eq("dim_name", dimName),
				chq.Eq("kind", ev.GetEvent().GetKind()),
				windows[i],
				// Exclusion = cookieless-0 rows only; inclusion = no predicate
				// (states merge across both key values). Both stay fast-path.
				chq.When(excludeCookielessForAgg(spec, ev.GetAggregation()), chq.Eq("cookieless", uint8(0))),
				botExclusionCond(excludeBots(spec), ""),
			)

		groupBy := []string{"t", "event_kind"}
		if len(bds) == 1 {
			groupBy = append(groupBy, "breakdown_0")
		}
		q.GroupBy(groupBy...)

		if srcCTEs[i] != nil {
			// First: top_grain reads it too.
			q.WithUnion(froms[i], srcCTEs[i])
		}
		if topVals[i] != nil {
			// Declaration order matters: top_vals selects FROM top_grain.
			q.With(topGrainNames[i], topGrains[i])
			q.With(topValNames[i], topVals[i])
		}
		queries = append(queries, q)
	}

	orderBy := []string{"t ASC", "event_kind ASC"}
	if len(bds) == 1 {
		orderBy = append(orderBy, "breakdown_0 ASC")
	}

	sql, args, err := chq.UnionAll(queries...).OrderBy(orderBy...).WithQueryCache(analyticsCacheTTL).Build()
	if err != nil {
		return TrendsQuery{}, fmt.Errorf("trends rollup: %w", err)
	}
	return TrendsQuery{sql: sql, args: args, properties: breakdownProps(bds)}, nil
}

// trendGridKey identifies a (time-bucket, breakdown-tuple) cell. UnixNano is
// Location-independent, so the int64 keys equal instants from any zone identically.
type trendGridKey struct {
	unixNano   int64
	breakdowns string
}

func newTrendGridKey(t time.Time, breakdowns []string) trendGridKey {
	return trendGridKey{
		unixNano:   t.UnixNano(),
		breakdowns: breakdownKey(breakdowns),
	}
}

func trendRowIdentityKey(kind string, gk trendGridKey) string {
	return kind + "\x00" + gk.breakdowns + "\x00" + strconv.FormatInt(gk.unixNano, 10)
}

// fillMultiEventTrendZeros adds zero-value rows for (time bucket, breakdown, event_kind)
// combinations absent from rollup output. Multi-event raw trends achieve the same via
// CROSS JOIN unpivot; rollup uses per-kind UNION ALL which omits empty cells.
//
// A kind that emitted an othersBucket row is only filled at breakdown values it
// actually names: top-N membership is per kind, so a value another kind names may
// already sit inside this one's othersBucket. Filling it would invent a flat-zero
// series for traffic that is in fact reported.
//
// Breakdown slices observed on input rows are preserved verbatim on synthesized rows:
// breakdownKey(nil) == breakdownKey([]string{""}) == "", so reconstructing from the
// joined-string key would lose the arity needed by GroupSeries' length check against
// properties.
func fillMultiEventTrendZeros(rows []TrendRow, eventKinds []string) []TrendRow {
	if len(eventKinds) <= 1 || len(rows) == 0 {
		return rows
	}

	// grid maps each cell to the breakdown slice from the first row observed there.
	// The slice is cloned so synthesized rows don't alias caller storage.
	grid := make(map[trendGridKey][]string)
	existing := make(map[string]struct{}, len(rows))
	named := make(map[string]map[string]struct{}, len(eventKinds))
	folded := make(map[string]bool, len(eventKinds))
	for _, r := range rows {
		gk := newTrendGridKey(r.Time, r.Breakdowns)
		if _, ok := grid[gk]; !ok {
			grid[gk] = append([]string(nil), r.Breakdowns...)
		}
		existing[trendRowIdentityKey(r.EventKind, gk)] = struct{}{}
		if named[r.EventKind] == nil {
			named[r.EventKind] = make(map[string]struct{})
		}
		named[r.EventKind][gk.breakdowns] = struct{}{}
		if slices.Contains(r.Breakdowns, othersBucket) {
			folded[r.EventKind] = true
		}
	}

	out := append([]TrendRow(nil), rows...)
	for gk, bdVals := range grid {
		// time.Unix returns Local; force UTC so synthesized rows match the zone
		// of rollup-returned rows.
		t := time.Unix(0, gk.unixNano).UTC()
		for _, kind := range eventKinds {
			if _, ok := named[kind][gk.breakdowns]; !ok && folded[kind] {
				continue
			}
			id := trendRowIdentityKey(kind, gk)
			if _, ok := existing[id]; ok {
				continue
			}
			out = append(out, TrendRow{Time: t, EventKind: kind, Breakdowns: bdVals, Value: 0})
			existing[id] = struct{}{}
		}
	}
	return out
}

// buildSegmentationFromRollup builds a scalar segmentation query against the
// rollup's $__total__ rows. Caller must have checked canUseEventRollup.
func buildSegmentationFromRollup(req *insightsv1.QueryRequest, projectID string) (ScalarQuery, error) {
	return buildSegmentationFromRollupSource(dailyRollup, req, projectID)
}

// buildSegmentationFromRollupSource is buildSegmentationFromRollup over either
// rollup table.
func buildSegmentationFromRollupSource(src rollupSource, req *insightsv1.QueryRequest, projectID string) (ScalarQuery, error) {
	events := req.GetSpec().GetEvents()
	if len(events) == 0 {
		return ScalarQuery{}, errors.New("segmentation rollup: no events")
	}
	aggExpr, ok := rollupAggExpr(aggregationType(req))
	if !ok {
		return ScalarQuery{}, fmt.Errorf("segmentation rollup: unsupported aggregation %s", aggregationType(req))
	}
	kindConds := make([]chq.Condition, len(events))
	for i, ev := range events {
		kindConds[i] = chq.Eq("kind", ev.GetEvent().GetKind())
	}

	from, window, srcCTE, err := src.rows(req, projectID, totalDimName, "rollup_src")
	if err != nil {
		return ScalarQuery{}, fmt.Errorf("segmentation rollup: %w", err)
	}
	q := chq.NewQuery()
	if srcCTE != nil {
		q.WithUnion(from, srcCTE)
	}
	sql, args, err := q.
		Select(aggExpr+" AS value").
		From(from).
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("dim_name", totalDimName),
			window,
			chq.When(excludeCookielessForAgg(req.GetSpec(), aggregationType(req)), chq.Eq("cookieless", uint8(0))),
			botExclusionCond(excludeBots(req.GetSpec()), ""),
			chq.Or(kindConds...),
		).
		WithQueryCache(analyticsCacheTTL).
		Build()
	if err != nil {
		return ScalarQuery{}, fmt.Errorf("segmentation rollup: %w", err)
	}
	return ScalarQuery{sql: sql, args: args}, nil
}

// trendsQueryForExecution returns the rollup-backed trends query when the request
// is rollup-eligible, else the raw-events query: an event rollup first
// (eventRollupFor), then, with choice's bit for it, the numeric rollup
// (numericRollupFor). Keeps BuildTrendsQuery a pure raw builder while routing
// transparently at execution time. The returned bool reports whether a rollup
// builder was used, so the caller classifies a build failure correctly without
// re-evaluating eligibility.
func trendsQueryForExecution(req *insightsv1.QueryRequest, projectID string, now time.Time, choice rollupChoice) (TrendsQuery, bool, error) {
	if req.GetSpec().GetSession() != nil {
		q, err := BuildSessionTrendsQuery(req, projectID)
		return q, false, err
	}
	if src, ok := eventRollupFor(req, now, choice); ok {
		q, err := buildTrendsFromRollupSource(src, req, projectID)
		return q, true, err
	}
	if choice.has(useNumericRollup) {
		if split, ok := numericRollupFor(req, now); ok {
			q, err := buildTrendsFromNumericRollup(split, req, projectID)
			return q, true, err
		}
	}
	q, err := BuildTrendsQuery(req, projectID)
	return q, false, err
}

// segmentationQueryForExecution mirrors trendsQueryForExecution for segmentation.
func segmentationQueryForExecution(req *insightsv1.QueryRequest, projectID string, now time.Time, choice rollupChoice) (ScalarQuery, bool, error) {
	if req.GetSpec().GetSession() != nil {
		q, err := BuildSessionSegmentationQuery(req, projectID)
		return q, false, err
	}
	if src, ok := eventRollupFor(req, now, choice); ok {
		q, err := buildSegmentationFromRollupSource(src, req, projectID)
		return q, true, err
	}
	if choice.has(useNumericRollup) {
		if split, ok := numericRollupFor(req, now); ok {
			q, err := buildSegmentationFromNumericRollup(split, req, projectID)
			return q, true, err
		}
	}
	q, err := BuildSegmentationQuery(req, projectID)
	return q, false, err
}

// canUseTopKRollup reports whether a top-K query can be served from the
// dimensional rollup: PROPERTY dimension on a materialized dim or EVENT_KIND
// dimension (the rollup's $__total__ rows carry per-kind totals), a
// rollup-expressible metric (TOTAL/UNIQUE_USERS/PER_USER_AVG; numeric
// property metrics need raw per-event values), no filter groups, and at most a
// kind-only scope (the rollup is keyed by kind; per-event property filters
// need raw events). The USER dimension always needs raw events (identity
// resolution + per-user values).
//
// Unlike canUseEventRollup, granularity is NOT consulted: top K has no time
// bucketing, so only the day-alignment window guard (rollupWindowAligned,
// checked by the dispatcher) decides whether the day-keyed rollup matches the
// raw instant filter.
//
// The duplicate-delivery over-count caveat documented on canUseEventRollup
// applies identically here, with the same shape-specific twist as ranking
// anywhere: near-tied dimensions can swap rank order. UNIQUE_USERS is immune.
func canUseTopKRollup(spec *insightsv1.InsightQuerySpec) bool {
	if spec.GetInsightType() != insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
		return false
	}
	tk := spec.GetTopK()
	if tk == nil {
		return false
	}
	if len(spec.GetFilterGroups()) != 0 {
		return false
	}
	if len(tk.GetScope().GetFilters()) != 0 {
		return false
	}
	// A dimension the rollup cannot serve falls back to the raw builder.
	//exhaustive:ignore
	switch tk.GetDimension() {
	case insightsv1.TopKQuery_DIMENSION_EVENT_KIND:
	case insightsv1.TopKQuery_DIMENSION_PROPERTY:
		if !isMaterializedDim(tk.GetProperty()) {
			return false
		}
	default:
		return false
	}
	_, ok := rollupAggExpr(tk.GetMetric())
	return ok
}

// buildTopKFromRollup builds the top-K query against the dimensional rollup,
// keeping the raw shape's tie-break, $others, is_others and row order. It ranks
// in a top_vals CTE and aggregates again, which is cheap over the
// pre-aggregated rollup. Caller must have checked canUseTopKRollup.
//
// WithSpillThreshold is deliberately omitted here (unlike the raw
// BuildTopKQuery): the rollup's GROUP BY cardinality is bounded by the
// materialized dimension's distinct values, not the unbounded raw event/user
// space, so it cannot blow the memory limit the way a raw scan can.
//
// Output aliases avoid the table's own dim_value column name (top_dim /
// dim_bucket) so ClickHouse alias substitution cannot turn
// `if(dim_value IN ..., dim_value, ...) AS dim_value` into a circular alias;
// the executor scans positionally, so result column names are free.
func buildTopKFromRollup(req *insightsv1.QueryRequest, projectID string) (TopKQuery, error) {
	return buildTopKFromRollupSource(dailyRollup, req, projectID)
}

// buildTopKFromRollupSource is buildTopKFromRollup over either rollup table.
func buildTopKFromRollupSource(src rollupSource, req *insightsv1.QueryRequest, projectID string) (TopKQuery, error) {
	tk := req.GetSpec().GetTopK()
	limit := int(tk.GetLimit())
	if limit == 0 {
		limit = defaultTopKLimit
	}

	aggExpr, ok := rollupAggExpr(tk.GetMetric())
	if !ok {
		return TopKQuery{}, fmt.Errorf("top k rollup: unsupported metric %s", tk.GetMetric())
	}

	var dimName, dimExpr string
	// Unreachable: canUseTopKRollup already rejected any other dimension, and this errors rather than guessing.
	//exhaustive:ignore
	switch tk.GetDimension() {
	case insightsv1.TopKQuery_DIMENSION_PROPERTY:
		dimName, dimExpr = tk.GetProperty(), "dim_value"
	case insightsv1.TopKQuery_DIMENSION_EVENT_KIND:
		dimName, dimExpr = totalDimName, "kind"
	default:
		return TopKQuery{}, fmt.Errorf("top k rollup: unsupported dimension %s", tk.GetDimension())
	}

	scopeKind := tk.GetScope().GetKind()
	from, window, srcCTE, err := src.rows(req, projectID, dimName, "rollup_src")
	if err != nil {
		return TopKQuery{}, fmt.Errorf("top k rollup: %w", err)
	}
	// withSrc declares the rows' CTE on a query that reads them.
	withSrc := func(q *chq.Query) *chq.Query {
		if srcCTE != nil {
			q.WithUnion(from, srcCTE)
		}
		return q
	}
	// The top_vals CTE and the outer re-aggregation scan the same rollup slice,
	// so they share one condition set. (No USER-dimension arm needed here:
	// canUseTopKRollup rejects it, so the rollup never ranks people.)
	conds := []chq.Condition{
		chq.Eq("project_id", projectID),
		chq.Eq("dim_name", dimName),
		window,
		chq.When(scopeKind != "", chq.Eq("kind", scopeKind)),
		// topKMetric, not tk.GetMetric(): the raw path (topk.go) normalises
		// UNSPECIFIED to TOTAL before asking, and both sides must feed the same
		// helper the same value. They agree today only because both map to false;
		// feeding the un-normalised value keeps a needless difference alive
		// between two paths whose whole contract is producing identical answers.
		chq.When(excludeCookielessForAgg(req.GetSpec(), topKMetric(tk)), chq.Eq("cookieless", uint8(0))),
		botExclusionCond(excludeBots(req.GetSpec()), ""),
	}

	// Omit-$others fast path mirrors buildTopKEvents: a single aggregation with
	// LIMIT over the rollup slice, no top_vals re-aggregation of the tail.
	// is_others stays projected (always 0) so the executor scan is unchanged.
	if tk.GetOmitOthers() {
		sql, args, err := withSrc(chq.NewQuery()).
			Select(
				dimExpr+" AS dim_bucket",
				"0 AS is_others",
				aggExpr+" AS value",
			).
			From(from).
			Where(conds...).
			GroupBy("dim_bucket").
			OrderBy("value DESC", "dim_bucket ASC").
			Limit(int64(limit)).
			WithQueryCache(analyticsCacheTTL).
			Build()
		if err != nil {
			return TopKQuery{}, fmt.Errorf("top k rollup: %w", err)
		}
		return TopKQuery{
			sql:       sql,
			args:      args,
			limit:     limit,
			dimension: tk.GetDimension(),
		}, nil
	}

	topVals := chq.NewQuery().
		Select(dimExpr+" AS top_dim").
		From(from).
		Where(conds...).
		GroupBy("top_dim").
		// Tie-break matches the raw builders: value DESC, dimension ASC.
		OrderBy(aggExpr+" DESC", "top_dim ASC").
		Limit(int64(limit))

	inTopVals := fmt.Sprintf("%s IN (SELECT top_dim FROM top_vals)", dimExpr)
	sql, args, err := withSrc(chq.NewQuery()).
		With("top_vals", topVals).
		Select(
			fmt.Sprintf("if(%s, %s, '%s') AS dim_bucket", inTopVals, dimExpr, topKOthersValue),
			fmt.Sprintf("if(%s, 0, 1) AS is_others", inTopVals),
			aggExpr+" AS value",
		).
		From(from).
		Where(conds...).
		GroupBy("dim_bucket", "is_others").
		OrderBy("is_others ASC", "value DESC", "dim_bucket ASC").
		WithQueryCache(analyticsCacheTTL).
		Build()
	if err != nil {
		return TopKQuery{}, fmt.Errorf("top k rollup: %w", err)
	}
	return TopKQuery{
		sql:       sql,
		args:      args,
		limit:     limit,
		dimension: tk.GetDimension(),
	}, nil
}

// topKQueryForExecution mirrors trendsQueryForExecution for top K: with
// choice's bit for it, the numeric rollup's query for a numeric metric by kind
// (numericRollupFor); else an event rollup's when structurally eligible
// (canUseTopKRollup) and its window suits the table (splitRollup30m, or
// rollupWindowAligned for the daily one); else the raw-events BuildTopKQuery.
func topKQueryForExecution(req *insightsv1.QueryRequest, projectID string, now time.Time, choice rollupChoice) (TopKQuery, bool, error) {
	if choice.has(useNumericRollup) {
		if split, ok := numericRollupFor(req, now); ok {
			q, err := buildTopKFromNumericRollup(split, req, projectID)
			return q, true, err
		}
	}
	if !canUseTopKRollup(req.GetSpec()) {
		q, err := BuildTopKQuery(req, projectID)
		return q, false, err
	}
	if choice.has(use30mRollup) {
		if split, ok := splitRollup30m(req.GetTimeRange(), now); ok {
			q, err := buildTopKFromRollupSource(rollup30mSource(split), req, projectID)
			return q, true, err
		}
	}
	if !choice.has(use30mRollup) && rollupWindowAligned(req.GetTimeRange(), now) {
		q, err := buildTopKFromRollup(req, projectID)
		return q, true, err
	}
	q, err := BuildTopKQuery(req, projectID)
	return q, false, err
}
