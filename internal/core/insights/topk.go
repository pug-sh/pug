package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// defaultTopKLimit mirrors the default breakdown top-N of 10.
const defaultTopKLimit = 10

// topKOthersValue is the synthetic dimension value for the overflow bucket.
// Clients identify the bucket by TopKRow.is_others, not this literal: a real
// dimension value can legitimately be the string "$others".
const topKOthersValue = "$others"

// TopKQuery is the compiled SQL for a top-K ranking insight.
type TopKQuery struct {
	sql       string
	args      []any
	limit     int
	dimension insightsv1.TopKQuery_Dimension
}

func (q TopKQuery) SQL() string                               { return q.sql }
func (q TopKQuery) Args() []any                               { return q.args }
func (q TopKQuery) Limit() int                                { return q.limit }
func (q TopKQuery) Dimension() insightsv1.TopKQuery_Dimension { return q.dimension }

// BuildTopKQuery builds the ranked raw-events top-K query for the request's
// dimension, dispatching to buildTopKEvents (PROPERTY/EVENT_KIND) or
// buildTopKUsers (USER). Execution-time dispatch (topKQueryForExecution in
// rollup.go) may route eligible PROPERTY/EVENT_KIND queries to the rollup
// instead; this builder stays a pure raw-events builder like BuildTrendsQuery.
// Each shape documents its own structure and $others handling.
//
// Every sort here is on a Float64 metric with a String tie-break, never
// DateTime64/UUID. The one ORDER BY ... LIMIT is the PROPERTY/EVENT_KIND
// omit-$others fast path (the USER one keeps rn <= limit and has no LIMIT),
// and its key sidesteps the mixed-type __topKFilter dynamic-filtering issue,
// so DisableTopKDynamicFiltering is not needed. TestBuildTopKQuery_OmitOthers
// pins that sort, and TestBuildTopKQuery_PropertyPromoted the ranking
// window's.
func BuildTopKQuery(req *insightsv1.QueryRequest, projectID string) (TopKQuery, error) {
	tk := req.GetSpec().GetTopK()
	if tk == nil {
		return TopKQuery{}, errors.New("top_k is required")
	}
	limit := int(tk.GetLimit())
	if limit == 0 {
		limit = defaultTopKLimit
	}

	var q *chq.Query
	var err error
	switch tk.GetDimension() {
	case insightsv1.TopKQuery_DIMENSION_PROPERTY, insightsv1.TopKQuery_DIMENSION_EVENT_KIND:
		q, err = buildTopKEvents(req, projectID, limit)
	case insightsv1.TopKQuery_DIMENSION_USER:
		q, err = buildTopKUsers(req, projectID, limit)
	default:
		return TopKQuery{}, fmt.Errorf("unsupported dimension %s", tk.GetDimension())
	}
	if err != nil {
		return TopKQuery{}, err
	}

	sql, args, err := q.
		WithQueryCache(analyticsCacheTTL).
		WithSpillThreshold(insightsSpillThresholdBytes).
		Build()
	if err != nil {
		return TopKQuery{}, err
	}
	return TopKQuery{
		sql:       sql,
		args:      args,
		limit:     limit,
		dimension: tk.GetDimension(),
	}, nil
}

// topKBaseConditions returns the WHERE conditions of the events scan:
// project/time window, optional event scope, and top-level filter groups
// (including profile-source filters, which compile to a distinct_id IN (ids
// union external_ids union aliases) subquery valid in any events WHERE).
func topKBaseConditions(req *insightsv1.QueryRequest, projectID, alias string) ([]chq.Condition, error) {
	spec := req.GetSpec()
	tk := spec.GetTopK()

	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}

	conds := []chq.Condition{
		chq.Eq(prefix+"project_id", projectID),
		chq.Gte(prefix+"occur_time", req.GetTimeRange().GetFrom().AsTime()),
		chq.Lt(prefix+"occur_time", req.GetTimeRange().GetTo().AsTime()),
	}

	// User-counting metrics exclude cookieless ids unless opted in; a top-K of
	// USERS ranks people themselves, so it is person-based regardless of metric.
	excludeCookieless := excludeCookielessForAgg(spec, topKMetric(tk)) ||
		(tk.GetDimension() == insightsv1.TopKQuery_DIMENSION_USER && excludeCookielessForPersons(spec))
	conds = append(conds, cookielessExclusionCond(excludeCookieless, alias))
	conds = append(conds, botExclusionCond(excludeBots(spec), alias))

	if tk.GetScope() != nil {
		scopeCond, err := chq.EventConditionAliased([]*commonv1.EventFilter{tk.GetScope()}, projectID, alias)
		if err != nil {
			return nil, fmt.Errorf("scope: %w", err)
		}
		conds = append(conds, scopeCond)
	}

	filterCond, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, alias)
	if err != nil {
		return nil, err
	}
	conds = append(conds, filterCond)
	return conds, nil
}

// buildTopKEvents builds the PROPERTY / EVENT_KIND shape as a single pass over
// events, the technique buildTopKUsers uses, with the same helpers
// (withRankedGroups for the CTEs, selectRankSplit for the outer query):
//
//	per_value: events grouped by the dimension value, emitting re-mergeable
//	           partial aggregates (topKMetricPartsFor)
//	ranked:    row_number() over per_value by the per-value metric value,
//	           ties broken on the value itself, ascending
//	outer:     rank-split into top-K rows vs the $others bucket, re-merging
//	           the partials
//
// Events are read once. Ranking in a CTE and then aggregating events again
// to split off $others would read the window twice, since ClickHouse inlines
// a CTE where it is used; the ranking here sorts one row per distinct value
// instead. The partials make every metric's $others exact, UNIQUE_USERS and
// PER_USER_AVG included: they carry a uniqState per value, and merging the
// bucket's states counts a user active under two of its values once.
// TestBuildTopKQuery_EventsScanOnce pins the single scan;
// TestIntegrationTopKMetrics pins each metric's rows and $others.
//
// Empty-string dimension values participate as a real row (consistent with
// breakdown behavior; for "top referrers" the empty/direct bucket is usually
// the largest and hiding it would mislead).
func buildTopKEvents(req *insightsv1.QueryRequest, projectID string, limit int) (*chq.Query, error) {
	tk := req.GetSpec().GetTopK()

	var dimExpr string
	// A dimension with no expression is rejected, not guessed.
	//exhaustive:ignore
	switch tk.GetDimension() {
	case insightsv1.TopKQuery_DIMENSION_PROPERTY:
		if tk.GetProperty() == "" {
			return nil, errors.New("property is required for PROPERTY dimension")
		}
		dimExpr = chq.PropertyExpr(tk.GetProperty())
	case insightsv1.TopKQuery_DIMENSION_EVENT_KIND:
		dimExpr = "kind"
	default:
		return nil, fmt.Errorf("unsupported dimension %s", tk.GetDimension())
	}

	conds, err := topKBaseConditions(req, projectID, "")
	if err != nil {
		return nil, err
	}

	// Omit-$others fast path: a single aggregation with LIMIT is the natural
	// "top K, no overflow"; there is no tail to merge, so no partials are kept.
	// is_others stays projected (always 0) so the executor scan and the TopKRow
	// contract are unchanged.
	if tk.GetOmitOthers() {
		aggExpr, err := aggregationExpr(topKMetric(tk), tk.GetMetricProperty())
		if err != nil {
			return nil, err
		}
		return chq.NewQuery().
			Select(
				dimExpr+" AS dim_value",
				"0 AS is_others",
				aggExpr+" AS value",
			).
			From("events").
			Where(conds...).
			GroupBy("dim_value").
			OrderBy("value DESC", "dim_value ASC").
			Limit(int64(limit)), nil
	}

	metric, err := topKMetricPartsFor(tk, "")
	if err != nil {
		return nil, err
	}
	scan := chq.NewQuery().From("events").Where(conds...)
	q := withRankedGroups(chq.NewQuery(), "per_value", scan, dimExpr, "dim_key", metric)
	return selectRankSplit(q, "dim_key", metric, limit), nil
}

// buildTopKUsers builds the USER shape as a single pass over events:
//
//	per_user: events LEFT ANY JOIN the profile identity union, grouped by the
//	          canonical user key, emitting re-mergeable partial aggregates
//	ranked:   row_number() over per_user by the per-user metric value
//	outer:    rank-split into top-K rows vs the $others bucket, re-merging the
//	          partials (exact for every supported metric; see topKMetricParts)
//
// Nothing here is referenced twice: ClickHouse inlines a CTE per reference,
// so a CTE referenced again over the joined scan would re-execute the events
// scan, the latest_profiles aggregation, and the join hash-table build. The
// ranking sort costs O(users log users) over already-aggregated rows, far
// cheaper than a second scan and join, and can spill (see withRankedGroups).
// TestBuildTopKQuery_UserDimension pins the single-reference shape (one events
// scan, one profiles read, one join) so a regression to a twice-referenced CTE
// is caught.
//
// The identity_union CTE (profiles.IdentityUnionCTE, the shared definition of
// a person's distinct_id set) maps every distinct_id of a profile to the
// canonical profile id; unidentified distinct_ids stay as themselves. See
// profiles.IdentityJoinedEvents for the LEFT ANY JOIN collision semantics.
func buildTopKUsers(req *insightsv1.QueryRequest, projectID string, limit int) (*chq.Query, error) {
	tk := req.GetSpec().GetTopK()

	// UNIQUE_USERS and PER_USER_AVG are rejected by proto CEL at the RPC
	// boundary (each USER group is a single user, so they are degenerate); the
	// error here is defensive for direct callers.
	if m := topKMetric(tk); m == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS ||
		m == insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG {
		return nil, fmt.Errorf("unsupported metric %s for USER dimension", m)
	}
	metric, err := topKMetricPartsFor(tk, "e")
	if err != nil {
		return nil, err
	}

	conds, err := topKBaseConditions(req, projectID, "e")
	if err != nil {
		return nil, err
	}

	scan := chq.NewQuery().From(profiles.IdentityJoinedEvents()).Where(conds...)
	base := withRankedGroups(profiles.WithIdentityUnion(chq.NewQuery(), projectID),
		"per_user", scan, profiles.IdentityUserKeyExpr(), "user_key", metric)

	// Omit-$others fast path: prune to the top `limit` ranked rows instead of
	// bucketing the tail. rn is a window-function alias from the ranked CTE, so
	// it is filtered on this outer scan over ranked (it cannot be referenced in
	// the SELECT that defines it). Each ranked row is one user, so the GROUP BY
	// yields singleton groups and mergeExpr reduces to rankExpr. is_others stays
	// projected (always 0) so the executor scan and the TopKRow contract hold.
	if tk.GetOmitOthers() {
		return base.
			Select(
				"user_key AS dim_value",
				"0 AS is_others",
				metric.mergeExpr+" AS value",
			).
			From("ranked").
			Where(chq.Lte("rn", int64(limit))).
			GroupBy("dim_value", "is_others").
			OrderBy("value DESC", "dim_value ASC"), nil
	}

	return selectRankSplit(base, "user_key", metric, limit), nil
}

// withRankedGroups adds to q the two CTEs a single-pass top K ranks with. The
// first, named cte, groups the rows of scan by keyExpr, projected as keyCol,
// into one row per key holding the metric's partials. The second, ranked,
// numbers those rows rn by the metric descending. Ties break on the key
// ascending, so the top K is deterministic and matches the breakdown bucketing
// convention (total DESC, value ASC).
//
// scan is the caller's FROM and WHERE, with no SELECT or GROUP BY of its own;
// this adds them. The caller builds it so that its project_id filter sits
// beside the table it reads, where the chqtenant lint checks it.
//
// The window's frame is the current row alone, which changes no rn, since
// row_number ignores its frame. The default frame starts at the partition's
// first row, and with no PARTITION BY ClickHouse then keeps every group in
// memory until it has numbered the last one, which no spill setting reaches.
// With this frame it releases each block once numbered, which leaves the
// GROUP BY and the sort feeding the window, both of which can spill, as the
// steps holding every group.
// TestBuildTopKQuery_RankingWindowFrame pins the frame on every shape.
func withRankedGroups(q *chq.Query, cte string, scan *chq.Query, keyExpr, keyCol string, metric topKMetricParts) *chq.Query {
	groupCols := []string{keyExpr + " AS " + keyCol}
	rankedCols := []string{keyCol}
	for _, p := range metric.partials {
		groupCols = append(groupCols, p.expr+" AS "+p.col)
		rankedCols = append(rankedCols, p.col)
	}
	rankedCols = append(rankedCols, "row_number() OVER (ORDER BY "+metric.rankExpr+" DESC, "+keyCol+
		" ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn")
	return q.
		With(cte, scan.Select(groupCols...).GroupBy(keyCol)).
		With("ranked", chq.NewQuery().Select(rankedCols...).From(cte))
}

// selectRankSplit completes q, which withRankedGroups prepared, as the
// rank-split over ranked: one row for each of the top limit keys, then an
// $others row merging the partials of the keys ranked past limit, when there
// are any. Rows come metric-descending with the bucket last.
func selectRankSplit(q *chq.Query, keyCol string, metric topKMetricParts, limit int) *chq.Query {
	return q.
		SelectExpr(fmt.Sprintf("if(rn <= ?, %s, '%s') AS dim_value", keyCol, topKOthersValue), int64(limit)).
		SelectExpr("if(rn <= ?, 0, 1) AS is_others", int64(limit)).
		Select(metric.mergeExpr+" AS value").
		From("ranked").
		GroupBy("dim_value", "is_others").
		OrderBy("is_others ASC", "value DESC", "dim_value ASC")
}

// topKMetric resolves the request metric, defaulting UNSPECIFIED to TOTAL.
func topKMetric(tk *insightsv1.TopKQuery) insightsv1.AggregationType {
	if m := tk.GetMetric(); m != insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED {
		return m
	}
	return insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
}

// topKPartial is one re-mergeable per-group aggregate: its expression and the
// column alias it is projected as. Pairing expr+col in a single struct makes the
// grouping projection and ranked-carry-through slices share one source, so a
// *length* mismatch between them can no longer arise. It does not (and cannot,
// for string-built SQL) guarantee that a metric's rankExpr/mergeExpr reference
// only the cols declared here; that coupling stays prose- and test-enforced.
type topKPartial struct {
	expr string // aggregate projection in the grouping CTE, e.g. "sum(...)"
	col  string // the alias it is projected AS, carried through the ranked CTE
}

// topKMetricParts holds a top K metric in re-mergeable form, so a single pass
// can rank groups (dimension values or users) by their final value and still
// compute the $others bucket exactly from the groups' partials:
//
//   - partials: the per-group aggregate projections (expr + carried column);
//     each becomes "expr AS col" in the grouping CTE and "col" in the ranked CTE
//   - rankExpr: the per-group metric value (over partials) used for ranking;
//     identical in semantics to aggregationExpr's per-group value, including
//     the collapse of all-NULL groups to 0
//   - mergeExpr: the metric over a *set* of groups (over the same partials).
//     For a top row the set is one group and mergeExpr reduces to rankExpr;
//     for $others it is the exact metric over the bucket's raw events: counts
//     and sums add, AVG re-divides summed numerator/denominator, MIN/MAX
//     re-minimize (NULL partials skipped by min/max, matching raw
//     NULL-skipping), and uniqMerge unions the groups' uniq states, so a user
//     in two groups counts once
type topKMetricParts struct {
	partials  []topKPartial
	rankExpr  string
	mergeExpr string
}

// topKMetricPartsFor builds the topKMetricParts for the request's metric,
// reading the events columns under alias ("" for none). Ranking reads a uniq
// state with finalizeAggregation, a plain function of the row; only the outer
// aggregation merges states.
func topKMetricPartsFor(tk *insightsv1.TopKQuery, alias string) (topKMetricParts, error) {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	metric := topKMetric(tk)

	// SUM, AVG, MIN and MAX aggregate metric_property read as a number.
	var num string
	if slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
	}, metric) {
		if tk.GetMetricProperty() == "" {
			return topKMetricParts{}, fmt.Errorf("metric_property is required for %s", metric)
		}
		num = "toFloat64OrNull(" + chq.PropertyExprAliased(tk.GetMetricProperty(), alias) + ")"
	}

	switch metric {
	case insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL:
		return topKMetricParts{
			partials:  []topKPartial{{expr: "count(*)", col: "cnt"}},
			rankExpr:  "toFloat64(cnt)",
			mergeExpr: "toFloat64(sum(cnt))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS:
		return topKMetricParts{
			partials:  []topKPartial{{expr: "uniqState(" + prefix + "distinct_id)", col: "users_state"}},
			rankExpr:  "toFloat64(finalizeAggregation(users_state))",
			mergeExpr: "toFloat64(uniqMerge(users_state))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG:
		return topKMetricParts{
			partials: []topKPartial{
				{expr: "count(*)", col: "cnt"},
				{expr: "uniqState(" + prefix + "distinct_id)", col: "users_state"},
			},
			rankExpr:  "if(finalizeAggregation(users_state) = 0, 0, toFloat64(cnt) / toFloat64(finalizeAggregation(users_state)))",
			mergeExpr: "if(uniqMerge(users_state) = 0, 0, toFloat64(sum(cnt)) / toFloat64(uniqMerge(users_state)))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_SUM:
		return topKMetricParts{
			partials:  []topKPartial{{expr: "sum(" + num + ")", col: "sum_num"}},
			rankExpr:  "ifNull(sum_num, 0)",
			mergeExpr: "ifNull(sum(sum_num), 0)",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_AVG:
		// avg is not re-mergeable from per-group avgs (groups contribute
		// different event counts), so carry numerator + non-NULL denominator
		// separately.
		return topKMetricParts{
			partials: []topKPartial{
				{expr: "sum(" + num + ")", col: "sum_num"},
				{expr: "count(" + num + ")", col: "cnt_num"},
			},
			rankExpr:  "if(cnt_num = 0, 0, sum_num / cnt_num)",
			mergeExpr: "if(sum(cnt_num) = 0, 0, sum(sum_num) / sum(cnt_num))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_MIN:
		return topKMetricParts{
			partials:  []topKPartial{{expr: "min(" + num + ")", col: "min_num"}},
			rankExpr:  "ifNull(min_num, 0)",
			mergeExpr: "ifNull(min(min_num), 0)",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_MAX:
		return topKMetricParts{
			partials:  []topKPartial{{expr: "max(" + num + ")", col: "max_num"}},
			rankExpr:  "ifNull(max_num, 0)",
			mergeExpr: "ifNull(max(max_num), 0)",
		}, nil
	default:
		return topKMetricParts{}, fmt.Errorf("unsupported metric %s", metric)
	}
}

// BuildTopKProfilesQuery builds the enrichment lookup for the winning user
// keys: the latest external_id and properties of each (non-deleted) profile
// whose id is in ids. Keys that are raw distinct_ids (no profile) simply match
// no row. Returns empty SQL when ids is empty; callers skip the query.
//
// Intentionally not query-cached: freshness over compute at K <= 100, matching
// the property-values / segment-users cache policy.
//
// This deliberately re-derives the "latest profile row" semantics inline (argMax
// by insert_time + an is_deleted HAVING over the raw `profiles` table) instead of
// reusing profiles.LatestProfilesCTE, so the `id IN (...)` filter is pushed into
// the scan and only the winning ids (at most K) are grouped, far cheaper than
// materializing every project profile through the CTE just to keep K of them. The
// cost is a second copy of the ReplacingMergeTree "latest" rule: if that
// dedup/tie-break convention changes, update LatestProfilesCTE AND this query.
func BuildTopKProfilesQuery(projectID string, ids []string) (string, []any, error) {
	if len(ids) == 0 {
		return "", nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
	inArgs := make([]any, len(ids))
	for i, id := range ids {
		inArgs[i] = id
	}
	return chq.NewQuery().
		Select(
			"id",
			"argMax(external_id, insert_time) AS external_id",
			// toJSONString keeps the scan a plain string; the executor decodes
			// it into map[string]any without the chcol.JSON machinery.
			"toJSONString(argMax(properties, insert_time)) AS properties_json",
		).
		From("profiles").
		Where(
			chq.Eq("project_id", projectID),
			chq.RawCond("id IN ("+placeholders+")", inArgs...),
		).
		GroupBy("id").
		Having("argMax(is_deleted, insert_time) = 0").
		Build()
}

// buildTopKResult translates executor rows into the proto result, attaching
// profile enrichment to USER-dimension rows whose key resolved to a profile.
// The $others bucket and unidentified distinct_ids stay un-enriched. Row order
// is preserved from SQL: top rows metric-descending, $others last. A property
// conversion failure degrades that one row to an un-propertied profile (see the
// inline note) rather than aborting the query.
func buildTopKResult(ctx context.Context, executor *Executor, projectID string, q TopKQuery, rows []TopKRow) (*insightsv1.TopKResult, error) {
	var profilesByID map[string]TopKProfileRow
	if q.Dimension() == insightsv1.TopKQuery_DIMENSION_USER {
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			if !r.IsOthers {
				ids = append(ids, r.DimensionValue)
			}
		}
		if len(ids) > 0 {
			sql, args, err := BuildTopKProfilesQuery(projectID, ids)
			if err != nil {
				// ids come from our own query output, so a build failure is an
				// internal bug, not client input.
				slog.ErrorContext(ctx, "failed to build top k profiles query", slogx.Error(err),
					slog.String("project_id", projectID))
				telemetry.RecordError(ctx, err)
				return nil, err
			}
			profilesByID, err = executor.QueryTopKProfiles(ctx, projectID, sql, args)
			if err != nil {
				if isContextError(err) {
					// Request cancellation / deadline is a lifecycle signal, not a
					// transient enrichment fault: propagate it so queryFailed and
					// dashboards.renderInsightTile surface CodeCanceled /
					// CodeDeadlineExceeded rather than masking it as a 200 with
					// partial (un-enriched) data.
					return nil, err
				}
				// Enrichment is strictly additive to an already-complete ranking:
				// QueryTopK has produced the ranked rows + values; profile id /
				// external_id / properties only decorate the USER rows. A transient
				// failure of this second query (already logged+recorded inside
				// QueryTopKProfiles) degrades to un-enriched rows rather than
				// discarding a good ranking, matching the per-row property-decode
				// degradation below. The BuildTopKProfilesQuery failure above stays
				// fatal on purpose: it builds from our own query output, so a failure
				// there signals a code bug, not a transient operational fault.
				slog.WarnContext(ctx, "top k profile enrichment query failed; returning un-enriched rows",
					slogx.Error(err), slog.String("project_id", projectID))
				profilesByID = nil
			}
		}
	}

	result := insightsv1.TopKResult_builder{Rows: make([]*insightsv1.TopKRow, 0, len(rows))}.Build()
	for _, r := range rows {
		row := insightsv1.TopKRow_builder{
			DimensionValue: proto.String(r.DimensionValue),
			Value:          proto.Float64(r.Value),
			IsOthers:       proto.Bool(r.IsOthers),
		}.Build()
		if p, ok := profilesByID[r.DimensionValue]; ok && !r.IsOthers {
			prof := insightsv1.TopKProfile_builder{Id: proto.String(p.ID), ExternalId: proto.String(p.ExternalID)}.Build()
			if len(p.Properties) > 0 {
				props, err := structpb.NewStruct(p.Properties)
				if err != nil {
					// Should be unreachable: ClickHouse property keys are always
					// strings, and json.Unmarshal into map[string]any only yields
					// types structpb.NewStruct accepts. Degrade to an un-propertied
					// profile rather than failing the whole query.
					slog.ErrorContext(ctx, "failed to convert top k profile properties", slogx.Error(err),
						slog.String("project_id", projectID), slog.String("profile_id", p.ID))
					telemetry.RecordError(ctx, err)
				} else {
					prof.SetProperties(props)
				}
			}
			row.SetProfile(prof)
		}
		result.SetRows(append(result.GetRows(), row))
	}
	return result, nil
}
