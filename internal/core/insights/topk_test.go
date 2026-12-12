package insights_test

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"

	"github.com/pug-sh/pug/internal/core/insights"
)

func topKRequest(tk *insightsv1.TopKQuery) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
			TopK:        tk,
		}.Build(),
		TimeRange:   timeRange("2024-01-01T00:00:00Z", "2024-01-07T00:00:00Z"),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

// TestBuildTopKQuery_PropertyPromoted verifies the PROPERTY-dimension shape for
// a promoted auto property: a per-value aggregation ranked by row_number, the
// $others collapse keyed on is_others, query cache, and the default limit of 10.
func TestBuildTopKQuery_PropertyPromoted(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
		Property:  proto.String("$browser"),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql, args := q.SQL(), q.Args()

	for _, want := range []string{
		"per_value AS (",
		"ranked AS (",
		"row_number() OVER (ORDER BY toFloat64(cnt) DESC, dim_key ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn",
		"if(rn <= ?, dim_key, '$others') AS dim_value",
		"AS is_others",
		"GROUP BY dim_value, is_others",
		"ORDER BY is_others ASC, value DESC, dim_value ASC",
		"SETTINGS use_query_cache = 1, query_cache_ttl = 60, max_bytes_before_external_group_by = 1073741824, max_bytes_before_external_sort = 1073741824, max_bytes_ratio_before_external_sort = 0",
		// $browser is a promoted column, not a map access.
		"browser",
		"count(*) AS cnt", // metric defaults to TOTAL
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("expected %q in SQL, got: %s", want, sql)
		}
	}
	if strings.Contains(sql, "auto_properties['$browser']") {
		t.Errorf("expected promoted column read for $browser, got map access: %s", sql)
	}

	// Cache tenant isolation: project_id must be a positional arg (once per scan).
	projCount, limitCount := 0, 0
	for _, a := range args {
		if a == "proj_123" {
			projCount++
		}
		if a == int64(10) {
			limitCount++
		}
	}
	if projCount != 1 {
		t.Errorf("expected project_id once in args (one events scan), got %d: %v", projCount, args)
	}
	// The limit rides as the rank-split arg, twice: dim_value and is_others.
	if limitCount != 2 {
		t.Errorf("expected default limit 10 twice in args, got %d: %v", limitCount, args)
	}
	if q.Limit() != 10 {
		t.Errorf("expected Limit() 10, got %d", q.Limit())
	}
}

// TestBuildTopKQuery_CustomProperty verifies the map-access read for a
// non-promoted custom property dimension and an explicit limit.
func TestBuildTopKQuery_CustomProperty(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
		Property:  proto.String("plan"),
		Limit:     proto.Int32(5),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(q.SQL(), "custom_properties['plan']") {
		t.Errorf("expected custom_properties map access, got: %s", q.SQL())
	}
	if strings.Contains(q.SQL(), "auto_properties['plan']") {
		t.Errorf("a key without $ must not read auto_properties, got: %s", q.SQL())
	}
	limitSeen := false
	for _, a := range q.Args() {
		if a == int64(5) {
			limitSeen = true
		}
	}
	if !limitSeen {
		t.Errorf("expected limit 5 in args, got: %v", q.Args())
	}
	if q.Limit() != 5 {
		t.Errorf("expected Limit() 5, got %d", q.Limit())
	}
}

// TestBuildTopKQuery_EventKind verifies the EVENT_KIND dimension groups on the
// kind column.
func TestBuildTopKQuery_EventKind(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
		Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := q.SQL()
	for _, want := range []string{
		"kind AS dim_key",
		"if(rn <= ?, dim_key, '$others') AS dim_value",
		"uniqState(distinct_id) AS users_state",
		"toFloat64(uniqMerge(users_state)) AS value",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("expected %q in SQL, got: %s", want, sql)
		}
	}
}

// TestBuildTopKQuery_OmitOthers verifies the omit-$others fast path for the raw
// builders: the synthetic bucket is gone (no '$others' literal), the ranking is
// pruned by LIMIT (events/kind) or rn<=limit (user), is_others stays projected
// as a constant 0, and the default keep-$others path is byte-identical whether
// the flag is unset or explicitly false.
func TestBuildTopKQuery_OmitOthers(t *testing.T) {
	t.Run("property_events_single_pass", func(t *testing.T) {
		req := topKRequest(insightsv1.TopKQuery_builder{
			Dimension:  insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
			Property:   proto.String("$browser"),
			Limit:      proto.Int32(5),
			OmitOthers: proto.Bool(true),
		}.Build())
		q, err := insights.BuildTopKQuery(req, "proj_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql := q.SQL()
		for _, want := range []string{
			"0 AS is_others",
			"GROUP BY dim_value",
			"ORDER BY value DESC, dim_value ASC",
			"LIMIT ?",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("expected %q in SQL, got: %s", want, sql)
			}
		}
		for _, bad := range []string{"'$others'", "is_others ASC"} {
			if strings.Contains(sql, bad) {
				t.Errorf("omit-others SQL must not contain %q, got: %s", bad, sql)
			}
		}
		if got := strings.Count(sql, "FROM events"); got != 1 {
			t.Errorf("expected exactly 1 events scan, got %d: %s", got, sql)
		}
		limitSeen := false
		for _, a := range q.Args() {
			if a == int64(5) {
				limitSeen = true
			}
		}
		if !limitSeen {
			t.Errorf("expected limit 5 in args, got: %v", q.Args())
		}
	})

	t.Run("event_kind", func(t *testing.T) {
		req := topKRequest(insightsv1.TopKQuery_builder{
			Dimension:  insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
			OmitOthers: proto.Bool(true),
		}.Build())
		q, err := insights.BuildTopKQuery(req, "proj_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql := q.SQL()
		if strings.Contains(sql, "'$others'") {
			t.Errorf("omit-others event-kind SQL must not bucket $others, got: %s", sql)
		}
		if !strings.Contains(sql, "kind AS dim_value") {
			t.Errorf("expected kind grouped as dim_value, got: %s", sql)
		}
	})

	t.Run("user_prunes_by_rn", func(t *testing.T) {
		req := topKRequest(insightsv1.TopKQuery_builder{
			Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
			Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
			MetricProperty: proto.String("order_amount"),
			Limit:          proto.Int32(3),
			OmitOthers:     proto.Bool(true),
		}.Build())
		q, err := insights.BuildTopKQuery(req, "proj_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql := q.SQL()
		// The re-mergeable per_user/ranked CTEs are retained; only the tail
		// bucketing is replaced by an rn<=limit prune.
		for _, want := range []string{
			"per_user AS (",
			"ranked AS (",
			"rn <= ?",
			"0 AS is_others",
			"ifNull(sum(sum_num), 0) AS value",
			"ORDER BY value DESC, dim_value ASC",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("expected %q in SQL, got: %s", want, sql)
			}
		}
		for _, bad := range []string{"'$others'", "is_others ASC", "if(rn <= ?, user_key"} {
			if strings.Contains(sql, bad) {
				t.Errorf("omit-others user SQL must not contain %q, got: %s", bad, sql)
			}
		}
		// limit appears once (the rn prune), not twice (the rank-split needs two).
		limitArgs := 0
		for _, a := range q.Args() {
			if a == int64(3) {
				limitArgs++
			}
		}
		if limitArgs != 1 {
			t.Errorf("expected limit once (rn prune), got %d: %v", limitArgs, q.Args())
		}
	})

	t.Run("default_path_unchanged_by_explicit_false", func(t *testing.T) {
		// Zero-value omit_others (false) keeps the $others bucket, and an
		// explicit false is byte-identical to leaving it unset: the
		// suppress-flag presence contract that makes every existing caller safe.
		base := func(omit *bool) *insightsv1.TopKQuery {
			return insightsv1.TopKQuery_builder{
				Dimension:  insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
				Property:   proto.String("$browser"),
				OmitOthers: omit,
			}.Build()
		}
		unset, err := insights.BuildTopKQuery(topKRequest(base(nil)), "proj_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		explicitFalse, err := insights.BuildTopKQuery(topKRequest(base(proto.Bool(false))), "proj_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if unset.SQL() != explicitFalse.SQL() {
			t.Errorf("explicit false must be byte-identical to unset:\nunset: %s\nfalse: %s", unset.SQL(), explicitFalse.SQL())
		}
		if !strings.Contains(unset.SQL(), "ranked AS (") || !strings.Contains(unset.SQL(), "'$others'") {
			t.Errorf("default path must keep the $others bucket, got: %s", unset.SQL())
		}
	})
}

// TestBuildTopKQuery_ScopeAndFiltersInTheScan verifies the event scope and
// top-level filter groups (including a profile-source filter) land in the one
// events scan, ahead of the rank-split limit args.
func TestBuildTopKQuery_ScopeAndFiltersInTheScan(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
		Property:  proto.String("$referrer"),
		Scope:     commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
	}.Build())
	req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
		Filters: []*commonv1.PropertyFilter{
			commonv1.PropertyFilter_builder{
				Property: proto.String("$country"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("US"),
			}.Build(),
			commonv1.PropertyFilter_builder{
				Property: proto.String("tier"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("pro"),
				Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
			}.Build(),
		},
	}.Build()})

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql, args := q.SQL(), q.Args()

	if !strings.Contains(sql, "kind = ?") {
		t.Errorf("expected scope kind condition, got: %s", sql)
	}
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile-source filter subquery, got: %s", sql)
	}

	if got := strings.Count(sql, "FROM events"); got != 1 {
		t.Errorf("expected exactly 1 events scan, got %d: %s", got, sql)
	}
	// Args layout is [scan args..., limit, limit]: the scan's WHERE carries
	// scope and filters, and the limit splits the ranked rows twice.
	if len(args) < 2 || args[len(args)-2] != int64(10) || args[len(args)-1] != int64(10) {
		t.Fatalf("expected the limit as the last two args, got: %v", args)
	}
	scanArgs := args[:len(args)-2]
	for _, v := range []any{"page_view", "US", "pro"} {
		if !slices.Contains(scanArgs, v) {
			t.Errorf("expected arg %v in scan args, got: %v", v, scanArgs)
		}
	}
}

// TestBuildTopKQuery_EventsScanOnce pins the PROPERTY and EVENT_KIND shapes to
// one events scan for every metric: the per-value aggregation keeps what each
// metric needs to merge the $others bucket, so nothing reads events twice.
func TestBuildTopKQuery_EventsScanOnce(t *testing.T) {
	for _, dim := range []insightsv1.TopKQuery_Dimension{
		insightsv1.TopKQuery_DIMENSION_PROPERTY,
		insightsv1.TopKQuery_DIMENSION_EVENT_KIND,
	} {
		for _, metric := range []insightsv1.AggregationType{
			insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
			insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
			insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG,
			insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
			insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
			insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
			insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
		} {
			t.Run(dim.String()+"/"+metric.String(), func(t *testing.T) {
				q, err := insights.BuildTopKQuery(topKRequest(insightsv1.TopKQuery_builder{
					Dimension:      dim.Enum(),
					Property:       proto.String("plan"),
					Metric:         metric.Enum(),
					MetricProperty: proto.String("amount"),
				}.Build()), "proj_123")
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				// ClickHouse inlines a CTE at each reference, so each is read once.
				for _, from := range []string{"FROM events", "FROM per_value", "FROM ranked"} {
					if got := strings.Count(q.SQL(), from); got != 1 {
						t.Errorf("expected %q once, got %d: %s", from, got, q.SQL())
					}
				}
				if !strings.Contains(q.SQL(), "'$others'") {
					t.Errorf("expected the $others bucket, got: %s", q.SQL())
				}
			})
		}
	}
}

// TestBuildTopKQuery_RankingWindowFrame pins the ranking window's frame to the
// current row on every shape that ranks with a window: PROPERTY and EVENT_KIND
// keeping $others, and USER with or without it, for each metric the dimension
// takes. The frame changes no rank, since row_number ignores it, but under the
// default frame ClickHouse holds every ranked group in memory (see
// withRankedGroups).
func TestBuildTopKQuery_RankingWindowFrame(t *testing.T) {
	const frame = " ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn"
	every := []insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
		insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
	}
	// A USER group is one user, so the user-counting metrics are rejected.
	perUser := []insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
	}
	shapes := []struct {
		name    string
		dim     insightsv1.TopKQuery_Dimension
		omit    bool
		metrics []insightsv1.AggregationType
	}{
		{"property", insightsv1.TopKQuery_DIMENSION_PROPERTY, false, every},
		{"event_kind", insightsv1.TopKQuery_DIMENSION_EVENT_KIND, false, every},
		{"user", insightsv1.TopKQuery_DIMENSION_USER, false, perUser},
		{"user_omit_others", insightsv1.TopKQuery_DIMENSION_USER, true, perUser},
	}
	for _, s := range shapes {
		for _, metric := range s.metrics {
			t.Run(s.name+"/"+metric.String(), func(t *testing.T) {
				q, err := insights.BuildTopKQuery(topKRequest(insightsv1.TopKQuery_builder{
					Dimension:      s.dim.Enum(),
					Property:       proto.String("plan"),
					Metric:         metric.Enum(),
					MetricProperty: proto.String("amount"),
					OmitOthers:     proto.Bool(s.omit),
				}.Build()), "proj_123")
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				sql := q.SQL()
				if got := strings.Count(sql, "row_number() OVER ("); got != 1 {
					t.Fatalf("expected one ranking window, got %d: %s", got, sql)
				}
				if !strings.Contains(sql, frame) {
					t.Errorf("expected the ranking window to end %q, got: %s", frame, sql)
				}
			})
		}
	}
}

// TestBuildTopKQuery_UserDimension verifies the single-pass USER shape:
// LEFT ANY JOIN onto identity_union, e.-aliased conditions, per-user partials
// with row_number ranking, and, critically, that events and each identity
// CTE appear exactly once (a CTE referenced twice would re-execute its scan).
// The CTE's own shape is pinned in the profiles package, next to its source.
func TestBuildTopKQuery_UserDimension(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
		Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
		MetricProperty: proto.String("order_amount"),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := q.SQL()
	for _, want := range []string{
		"latest_profiles AS (",
		"latest_profile_aliases AS (",
		"per_user AS (",
		"ranked AS (",
		"LEFT ANY JOIN",
		"i.project_id = e.project_id AND i.distinct_id = e.distinct_id",
		"if(i.profile_id = '', e.distinct_id, i.profile_id) AS user_key",
		"e.project_id = ?",
		"e.occur_time >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')",
		"AS sum_num", // per-user partial
		"row_number() OVER (ORDER BY ifNull(sum_num, 0) DESC, user_key ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn",
		"if(rn <= ?, user_key, '$others') AS dim_value",
		"ifNull(sum(sum_num), 0) AS value", // re-merge over partials
		"SETTINGS use_query_cache = 1",
		// WithSpillThreshold sets both group-by and sort spill thresholds.
		"max_bytes_before_external_group_by = 1073741824",
		"max_bytes_before_external_sort = 1073741824",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("expected %q in SQL, got: %s", want, sql)
		}
	}
	if !strings.Contains(sql, "custom_properties['order_amount']") {
		t.Errorf("expected order_amount map access, got: %s", sql)
	}
	// Single-pass invariants: one events scan, one profiles read, one
	// latest_profiles reference, one join build. Regressing to a
	// twice-referenced CTE would double these.
	if got := strings.Count(sql, "FROM events"); got != 1 {
		t.Errorf("expected exactly 1 events scan, got %d: %s", got, sql)
	}
	if got := strings.Count(sql, "FROM profiles"); got != 1 {
		t.Errorf("expected exactly 1 profiles read (inside latest_profiles), got %d: %s", got, sql)
	}
	if got := strings.Count(sql, "latest_profiles p"); got != 1 {
		t.Errorf("expected exactly 1 latest_profiles reference, got %d: %s", got, sql)
	}
	if got := strings.Count(sql, "FROM latest_profile_aliases"); got != 1 {
		t.Errorf("expected exactly 1 latest_profile_aliases reference, got %d: %s", got, sql)
	}
	if got := strings.Count(sql, "LEFT ANY JOIN"); got != 1 {
		t.Errorf("expected exactly 1 identity join, got %d: %s", got, sql)
	}
	if q.Dimension() != insightsv1.TopKQuery_DIMENSION_USER {
		t.Errorf("expected USER dimension on query, got %s", q.Dimension())
	}

	// The limit rides as the rank-split arg (twice: dim_value + is_others).
	limitArgs := 0
	for _, a := range q.Args() {
		if a == int64(10) {
			limitArgs++
		}
	}
	if limitArgs != 2 {
		t.Errorf("expected default limit 10 twice in args (rank split), got %d: %v", limitArgs, q.Args())
	}
}

// TestBuildTopKQuery_UserAvgPartials pins the AVG re-merge contract: avg is
// not re-mergeable from per-user avgs, so the query must carry numerator and
// non-NULL denominator separately and re-divide their sums.
func TestBuildTopKQuery_UserAvgPartials(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
		Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_AVG.Enum(),
		MetricProperty: proto.String("order_amount"),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{
		"AS sum_num",
		"AS cnt_num",
		"row_number() OVER (ORDER BY if(cnt_num = 0, 0, sum_num / cnt_num) DESC, user_key ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn",
		"if(sum(cnt_num) = 0, 0, sum(sum_num) / sum(cnt_num)) AS value",
	} {
		if !strings.Contains(q.SQL(), want) {
			t.Errorf("expected %q in SQL, got: %s", want, q.SQL())
		}
	}
}

// TestBuildTopKQuery_UserScopeUsesAliasedColumn verifies the event scope in a
// USER-dimension query references the e.-aliased column inside the per_user
// CTE. A regression where topKBaseConditions drops the "e" prefix would only
// surface in integration tests against ClickHouse otherwise.
func TestBuildTopKQuery_UserScopeUsesAliasedColumn(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
		Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
		MetricProperty: proto.String("order_amount"),
		Scope:          commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := q.SQL()
	if !strings.Contains(sql, "e.kind = ?") {
		t.Errorf("expected e.-aliased scope condition in per_user CTE, got: %s", sql)
	}
	if strings.Contains(sql, "(kind = ?") || strings.Contains(sql, " kind = ?") {
		t.Errorf("scope must not use the unaliased kind column, got: %s", sql)
	}
}

// TestBuildTopKQuery_UserMinPartials pins the MIN re-merge contract: per-user
// min(...) partial, ifNull(...,0) ranking, and ifNull(min(...),0) merge.
func TestBuildTopKQuery_UserMinPartials(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
		Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_MIN.Enum(),
		MetricProperty: proto.String("order_amount"),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{
		"AS min_num",
		"row_number() OVER (ORDER BY ifNull(min_num, 0) DESC, user_key ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn",
		"ifNull(min(min_num), 0) AS value",
	} {
		if !strings.Contains(q.SQL(), want) {
			t.Errorf("expected %q in SQL, got: %s", want, q.SQL())
		}
	}
}

// TestBuildTopKQuery_UserMaxPartials pins the MAX re-merge contract: per-user
// max(...) partial, ifNull(...,0) ranking, and ifNull(max(...),0) merge.
func TestBuildTopKQuery_UserMaxPartials(t *testing.T) {
	req := topKRequest(insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
		Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_MAX.Enum(),
		MetricProperty: proto.String("order_amount"),
	}.Build())

	q, err := insights.BuildTopKQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{
		"AS max_num",
		"row_number() OVER (ORDER BY ifNull(max_num, 0) DESC, user_key ASC ROWS BETWEEN CURRENT ROW AND CURRENT ROW) AS rn",
		"ifNull(max(max_num), 0) AS value",
	} {
		if !strings.Contains(q.SQL(), want) {
			t.Errorf("expected %q in SQL, got: %s", want, q.SQL())
		}
	}
}

// TestBuildTopKQuery_Errors verifies defensive builder errors for inputs the
// proto CEL rules reject at the RPC boundary (direct callers bypass them).
func TestBuildTopKQuery_Errors(t *testing.T) {
	tests := []struct {
		name string
		tk   *insightsv1.TopKQuery
	}{
		{name: "missing_top_k", tk: nil},
		{name: "unspecified_dimension", tk: &insightsv1.TopKQuery{}},
		{
			name: "property_dimension_without_property",
			tk: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
			}.Build(),
		},
		{
			name: "user_dimension_unique_users",
			tk: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
				Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
			}.Build(),
		},
		{
			name: "user_dimension_per_user_avg",
			tk: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
				Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG.Enum(),
			}.Build(),
		},
		{
			name: "user_dimension_sum_without_property",
			tk: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
				Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
			}.Build(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := insights.BuildTopKQuery(topKRequest(tt.tk), "proj_123"); err == nil {
				t.Error("expected builder error, got nil")
			}
		})
	}
}

// TestBuildTopKProfilesQuery verifies placeholder expansion and the empty-ids
// short-circuit of the enrichment lookup.
func TestBuildTopKProfilesQuery(t *testing.T) {
	t.Run("empty_ids_short_circuit", func(t *testing.T) {
		sql, args, err := insights.BuildTopKProfilesQuery("proj_123", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sql != "" || args != nil {
			t.Errorf("expected empty SQL and args, got %q / %v", sql, args)
		}
	})

	t.Run("placeholder_expansion", func(t *testing.T) {
		ids := []string{"p1", "p2", "p3"}
		sql, args, err := insights.BuildTopKProfilesQuery("proj_123", ids)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(sql, "id IN (?, ?, ?)") {
			t.Errorf("expected 3 placeholders, got: %s", sql)
		}
		// project_id + 3 ids
		if len(args) != 4 {
			t.Errorf("expected 4 args, got %d: %v", len(args), args)
		}
		for _, want := range []string{
			"argMax(external_id, insert_time) AS external_id",
			"toJSONString(argMax(properties, insert_time)) AS properties_json",
			"HAVING argMax(is_deleted, insert_time) = 0",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("expected %q in SQL, got: %s", want, sql)
			}
		}
		if strings.Contains(sql, "use_query_cache") {
			t.Errorf("enrichment lookup must not be query-cached, got: %s", sql)
		}
	})
}
