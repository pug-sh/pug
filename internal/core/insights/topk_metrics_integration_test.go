package insights_test

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// tkmEvent is one seeded row for TestIntegrationTopKMetrics. Custom values
// carry their own Variant type, the way the SDKs send numbers.
type tkmEvent struct {
	distinctID, kind string
	auto, custom     map[string]chcol.Variant
}

func tkmInt(v int64) chcol.Variant     { return chcol.NewVariantWithType(v, "Int64") }
func tkmFloat(v float64) chcol.Variant { return chcol.NewVariantWithType(v, "Float64") }
func tkmText(v string) chcol.Variant   { return chcol.NewVariantWithType(v, "String") }

// TestIntegrationTopKMetrics pins the raw PROPERTY and EVENT_KIND top K for
// every metric against hand-computed results: the top rows, the $others bucket
// each metric needs (UNIQUE_USERS counting a user once across the bucket's
// values, AVG re-dividing sums rather than averaging averages, MIN and MAX
// skipping a value with no numbers), ties at the limit, a limit above the
// number of values, the empty value as a real row, and both states of the bot
// and cookieless toggles.
//
// The seed, kind tkm_view, by plan (a custom key) with dur (a custom number):
//
//	plan   rows                                  TOTAL  users (no cookieless)  dur
//	pro    u1 10, u1 20, u2 30.0, u3 "40"            4  u1 u2 u3               10 20 30 40
//	team   u4 5, u5 15, u5 -, cookieless-c1 -        4  u4 u5                  5 15
//	free   u1 1, u6 2, (bot) 1000                    2  u1 u6                  1 2
//	trial  u6 "abc", u4 -, cookieless-c2 - x2        4  u6 u4                  none
//	(none) u3 7                                      1  u3                     7
//
// The bot row counts only with include_bots. Cookieless rows count toward
// every metric except UNIQUE_USERS and PER_USER_AVG unless include_cookieless.
//
// The custom_map_only cases pin that a key without '$' is read from
// custom_properties alone, in the dimension, the metric and both kinds of
// filter: rows of kind tkm_stray also carry such keys in auto_properties, as
// an event stored before ingestion checked the key rules can, and none of
// these reads sees them.
//
// Each case runs again with omit_others, which ranks with one aggregation
// ordered and cut by LIMIT rather than the rank split: it must return the same
// top rows, without the bucket.
func TestIntegrationTopKMetrics(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_topk_metrics"
	day := time.Date(2024, 12, 2, 10, 0, 0, 0, time.UTC)
	window := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(2024, 12, 2, 0, 0, 0, 0, time.UTC)),
		To:   timestamppb.New(time.Date(2024, 12, 3, 0, 0, 0, 0, time.UTC)),
	}.Build()

	plan := func(p string) map[string]chcol.Variant { return map[string]chcol.Variant{"plan": tkmText(p)} }
	planDur := func(p string, dur chcol.Variant) map[string]chcol.Variant {
		return map[string]chcol.Variant{"plan": tkmText(p), "dur": dur}
	}
	bot := map[string]chcol.Variant{"$bot": chcol.NewVariantWithType(true, "Bool"), "$platform": tkmText("web")}
	seed := []tkmEvent{
		{"u1", "tkm_view", nil, planDur("pro", tkmInt(10))},
		{"u1", "tkm_view", nil, planDur("pro", tkmInt(20))},
		{"u2", "tkm_view", nil, planDur("pro", tkmFloat(30))},
		{"u3", "tkm_view", nil, planDur("pro", tkmText("40"))},
		{"u4", "tkm_view", nil, planDur("team", tkmInt(5))},
		{"u5", "tkm_view", nil, planDur("team", tkmInt(15))},
		{"u5", "tkm_view", nil, plan("team")},
		{"cookieless-c1", "tkm_view", nil, plan("team")},
		{"u1", "tkm_view", nil, planDur("free", tkmInt(1))},
		{"u6", "tkm_view", nil, planDur("free", tkmInt(2))},
		{"botty", "tkm_view", bot, planDur("free", tkmInt(1000))},
		{"u6", "tkm_view", nil, planDur("trial", tkmText("abc"))},
		{"u4", "tkm_view", nil, plan("trial")},
		{"cookieless-c2", "tkm_view", nil, plan("trial")},
		{"cookieless-c2", "tkm_view", nil, plan("trial")},
		{"u3", "tkm_view", nil, map[string]chcol.Variant{"dur": tkmInt(7)}},
		// One kind for the EVENT_KIND case; the cookieless row counts toward AVG.
		{"u1", "tkm_fg", nil, map[string]chcol.Variant{"dur": tkmInt(100)}},
		{"u2", "tkm_fg", nil, map[string]chcol.Variant{"dur": tkmInt(300)}},
		{"cookieless-c1", "tkm_fg", nil, map[string]chcol.Variant{"dur": tkmInt(500)}},
		// Negative numbers for MAX: a value with no numbers ranks at 0, above
		// them, so only a positive value keeps it out of the top row.
		{"u1", "tkm_neg", nil, map[string]chcol.Variant{"plan": tkmText("e"), "delta": tkmInt(10)}},
		{"u1", "tkm_neg", nil, plan("c")},
		{"u1", "tkm_neg", nil, map[string]chcol.Variant{"plan": tkmText("a"), "delta": tkmInt(-1)}},
		{"u1", "tkm_neg", nil, map[string]chcol.Variant{"plan": tkmText("b"), "delta": tkmInt(-3)}},
		{"u1", "tkm_neg", nil, map[string]chcol.Variant{"plan": tkmText("d"), "delta": tkmInt(-5)}},
		// Non-$ keys in the auto map, which no writer that validates events can
		// store: reads take the custom map's value and ignore these.
		{"s1", "tkm_stray", map[string]chcol.Variant{"plan": tkmText("stray"), "dur": tkmText("999")}, planDur("pro", tkmInt(5))},
		{"s2", "tkm_stray", map[string]chcol.Variant{"plan": tkmText("stray")}, nil},
	}
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	for i, e := range seed {
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), projectID, e.distinctID, e.kind, e.auto, e.custom,
			day.Add(time.Duration(i)*time.Minute), uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	type toggles struct{ bots, cookieless bool }
	run := func(t *testing.T, tk *insightsv1.TopKQuery, tg toggles, filters []*commonv1.PropertyFilter) []insights.TopKRow {
		t.Helper()
		req := insightsv1.QueryRequest_builder{
			Spec: insightsv1.InsightQuerySpec_builder{
				InsightType:       insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
				TopK:              tk,
				IncludeBots:       proto.Bool(tg.bots),
				IncludeCookieless: proto.Bool(tg.cookieless),
			}.Build(),
			TimeRange:   window,
			Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		}.Build()
		if len(filters) > 0 {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: filters}.Build()})
		}
		q, err := insights.BuildTopKQuery(req, projectID)
		if err != nil {
			t.Fatalf("BuildTopKQuery: %v", err)
		}
		rows, err := executor.QueryTopK(ctx, projectID, q)
		if err != nil {
			t.Fatalf("QueryTopK: %v", err)
		}
		return rows
	}
	const (
		total      = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		uniq       = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
		perUserAvg = insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
		sum        = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		avg        = insightsv1.AggregationType_AGGREGATION_TYPE_AVG
		minimum    = insightsv1.AggregationType_AGGREGATION_TYPE_MIN
		maximum    = insightsv1.AggregationType_AGGREGATION_TYPE_MAX
	)
	byPlan := func(metric insightsv1.AggregationType, limit int32) *insightsv1.TopKQuery {
		tk := insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
			Property:  proto.String("plan"),
			Scope:     commonv1.EventFilter_builder{Kind: proto.String("tkm_view")}.Build(),
			Metric:    metric.Enum(),
			Limit:     proto.Int32(limit),
		}.Build()
		if slices.Contains([]insightsv1.AggregationType{sum, avg, minimum, maximum}, metric) {
			tk.SetMetricProperty("dur")
		}
		return tk
	}
	top := func(dim string, v float64) insights.TopKRow { return insights.TopKRow{DimensionValue: dim, Value: v} }
	others := func(v float64) insights.TopKRow {
		return insights.TopKRow{DimensionValue: "$others", IsOthers: true, Value: v}
	}
	strayKind := func(metric insightsv1.AggregationType, metricProperty string) *insightsv1.TopKQuery {
		return insightsv1.TopKQuery_builder{
			Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
			Scope:          commonv1.EventFilter_builder{Kind: proto.String("tkm_stray")}.Build(),
			Metric:         metric.Enum(),
			MetricProperty: proto.String(metricProperty),
			Limit:          proto.Int32(10),
		}.Build()
	}
	tests := []struct {
		name    string
		tk      *insightsv1.TopKQuery
		tg      toggles
		filters []*commonv1.PropertyFilter
		want    []insights.TopKRow
	}{
		{
			// pro, team and trial tie at 4. The tie-break on the value itself
			// keeps pro and team and sends trial to $others with free and the
			// empty value.
			name: "total_tie_at_limit",
			tk:   byPlan(total, 2),
			want: []insights.TopKRow{top("pro", 4), top("team", 4), others(4 + 2 + 1)},
		},
		{
			name: "total_limit_above_value_count_has_no_others",
			tk:   byPlan(total, 10),
			want: []insights.TopKRow{top("pro", 4), top("team", 4), top("trial", 4), top("free", 2), top("", 1)},
		},
		{
			// free, team and trial tie at 2 users. $others is team, trial and the
			// empty value: u4 is in both team and trial, so it holds 4 users, not
			// the 5 that summing each value's count would give.
			name: "unique_users_counts_a_user_once_across_others",
			tk:   byPlan(uniq, 2),
			want: []insights.TopKRow{top("pro", 3), top("free", 2), others(4)},
		},
		{
			// With cookieless ids counted, team and trial gain a user each:
			// $others is trial, free and the empty value, {u6 u4 c2 u1 u3}.
			name: "unique_users_include_cookieless",
			tk:   byPlan(uniq, 2),
			tg:   toggles{cookieless: true},
			want: []insights.TopKRow{top("pro", 3), top("team", 3), others(5)},
		},
		{
			// $others: free, trial and the empty value hold 5 events from
			// {u1 u6 u4 u3}, so 5/4. Averaging the per-value ratios gives 1.
			name: "per_user_avg_others_divides_events_by_union_of_users",
			tk:   byPlan(perUserAvg, 2),
			want: []insights.TopKRow{top("team", 1.5), top("pro", 4.0/3.0), others(5.0 / 4.0)},
		},
		{
			// team's 1.5 beats pro's 4/3, though pro has more events. $others
			// holds 9 events from {u1 u2 u3 u4 u6}; ranking by events would keep
			// pro and give 8/5.
			name: "per_user_avg_ranks_by_the_ratio",
			tk:   byPlan(perUserAvg, 1),
			want: []insights.TopKRow{top("team", 1.5), others(9.0 / 5.0)},
		},
		{
			name: "sum",
			tk:   byPlan(sum, 2),
			want: []insights.TopKRow{top("pro", 100), top("team", 20), others(7 + 3 + 0)},
		},
		{
			// The bot's 1000 lifts free to the top and only with include_bots.
			name: "sum_include_bots",
			tk:   byPlan(sum, 2),
			tg:   toggles{bots: true},
			want: []insights.TopKRow{top("free", 1003), top("pro", 100), others(20 + 7 + 0)},
		},
		{
			// $others: (7 + 1 + 2) over 3 numbers; trial has none. The average
			// of the three values' averages would be (7 + 1.5 + 0) / 3.
			name: "avg_others_divides_sum_by_count",
			tk:   byPlan(avg, 2),
			want: []insights.TopKRow{top("pro", 25), top("team", 10), others(10.0 / 3.0)},
		},
		{
			// The empty value ranks as a real row. $others is min(5, 1) over
			// team and free; trial has no numbers and must not count as 0.
			name: "min_others_skips_a_value_with_no_numbers",
			tk:   byPlan(minimum, 2),
			want: []insights.TopKRow{top("pro", 10), top("", 7), others(1)},
		},
		{
			name: "max",
			tk:   byPlan(maximum, 2),
			want: []insights.TopKRow{top("pro", 40), top("team", 15), others(7)},
		},
		{
			// $others is c (no numbers), a, b and d: max(-1, -3, -5) = -1.
			// Reading c as 0 would make it 0.
			name: "max_others_skips_a_value_with_no_numbers",
			tk: insightsv1.TopKQuery_builder{
				Dimension:      insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
				Property:       proto.String("plan"),
				Scope:          commonv1.EventFilter_builder{Kind: proto.String("tkm_neg")}.Build(),
				Metric:         maximum.Enum(),
				MetricProperty: proto.String("delta"),
				Limit:          proto.Int32(1),
			}.Build(),
			want: []insights.TopKRow{top("e", 10), others(-1)},
		},
		{
			// One kind in scope, so one row and no $others. AVG counts the
			// cookieless 500: (100 + 300 + 500) / 3.
			name: "event_kind_scoped_to_one_kind",
			tk: insightsv1.TopKQuery_builder{
				Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
				Scope:          commonv1.EventFilter_builder{Kind: proto.String("tkm_fg")}.Build(),
				Metric:         avg.Enum(),
				MetricProperty: proto.String("dur"),
				Limit:          proto.Int32(10),
			}.Build(),
			want: []insights.TopKRow{top("tkm_fg", 300)},
		},
		{
			// s1's plan is pro and s2 has none; the auto map's "stray" is never read.
			name: "custom_map_only_dimension",
			tk: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
				Property:  proto.String("plan"),
				Scope:     commonv1.EventFilter_builder{Kind: proto.String("tkm_stray")}.Build(),
				Limit:     proto.Int32(10),
			}.Build(),
			want: []insights.TopKRow{top("", 1), top("pro", 1)},
		},
		{
			name: "custom_map_only_numeric_metric",
			tk:   strayKind(sum, "dur"),
			want: []insights.TopKRow{top("tkm_stray", 5)},
		},
		{
			name: "custom_map_only_string_filter",
			tk:   strayKind(total, ""),
			filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("plan"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("pro"),
			}.Build()},
			want: []insights.TopKRow{top("tkm_stray", 1)},
		},
		{
			// s1's dur is 5, so no row passes; the auto map's 999 would.
			name: "custom_map_only_numeric_filter",
			tk:   strayKind(total, ""),
			filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("dur"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
				Value:    proto.String("100"),
			}.Build()},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertTopKRows(t, run(t, tt.tk, tt.tg, tt.filters), tt.want)
			t.Run("omit_others", func(t *testing.T) {
				tk := proto.CloneOf(tt.tk)
				tk.SetOmitOthers(true)
				want := slices.DeleteFunc(slices.Clone(tt.want), func(r insights.TopKRow) bool { return r.IsOthers })
				assertTopKRows(t, run(t, tk, tt.tg, tt.filters), want)
			})
		})
	}
}

// assertTopKRows compares rows in order. Values compare within 1e-9 so a
// division such as 4/3 doesn't depend on its last bit.
func assertTopKRows(t *testing.T, got, want []insights.TopKRow) {
	t.Helper()
	same := len(got) == len(want)
	for i := 0; same && i < len(want); i++ {
		g, w := got[i], want[i]
		same = g.DimensionValue == w.DimensionValue && g.IsOthers == w.IsOthers && math.Abs(g.Value-w.Value) <= 1e-9
	}
	if !same {
		t.Errorf("rows = %+v\nwant   %+v", got, want)
	}
}
