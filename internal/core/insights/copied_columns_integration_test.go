package insights_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationCopiedColumns runs insights that read screenName and
// $appVersion through their copied columns: a top K ranking screens, both
// toggles each way; a funnel broken down by app version, which reads the
// column under the identity join's alias; and a segmentation filtered on each
// key. The seed, all kind cc_screen but two cc_buy:
//
//	user           screenName  $appVersion
//	u1             Home, Cart  2.0, then cc_buy
//	u2             Home        2.0
//	u3             Home        1.9
//	u4             Cart        1.9, then cc_buy
//	u5             Settings    1.9
//	botty (bot)    Home        2.0
//	cookieless-c1  Cart        1.9
func TestIntegrationCopiedColumns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_copied_columns"
	day := time.Date(2024, 12, 2, 10, 0, 0, 0, time.UTC)
	window := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(2024, 12, 2, 0, 0, 0, 0, time.UTC)),
		To:   timestamppb.New(time.Date(2024, 12, 3, 0, 0, 0, 0, time.UTC)),
	}.Build()

	text := func(v string) chcol.Variant { return chcol.NewVariantWithType(v, "String") }
	seed := []struct {
		distinctID, kind, screen, version string
		bot                               bool
	}{
		{"u1", "cc_screen", "Home", "2.0", false},
		{"u1", "cc_screen", "Cart", "2.0", false},
		{"u2", "cc_screen", "Home", "2.0", false},
		{"u3", "cc_screen", "Home", "1.9", false},
		{"u4", "cc_screen", "Cart", "1.9", false},
		{"u5", "cc_screen", "Settings", "1.9", false},
		{"botty", "cc_screen", "Home", "2.0", true},
		{"cookieless-c1", "cc_screen", "Cart", "1.9", false},
		{"u1", "cc_buy", "", "2.0", false},
		{"u4", "cc_buy", "", "1.9", false},
	}
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	for i, e := range seed {
		auto := map[string]chcol.Variant{"$appVersion": text(e.version)}
		if e.bot {
			auto["$bot"] = chcol.NewVariantWithType(true, "Bool")
			auto["$platform"] = text("web")
		}
		custom := map[string]chcol.Variant{}
		if e.screen != "" {
			custom["screenName"] = text(e.screen)
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), projectID, e.distinctID, e.kind, auto, custom,
			day.Add(time.Duration(i)*time.Minute), uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	readsColumn := func(t *testing.T, sql, column, mapRead string) {
		t.Helper()
		if !strings.Contains(sql, column) || strings.Contains(sql, mapRead) {
			t.Errorf("SQL reads %s from the map, want the column %s:\n%s", mapRead, column, sql)
		}
	}
	screen := func(kind string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
	}
	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL

	t.Run("top_k", func(t *testing.T) {
		run := func(t *testing.T, bots, cookieless bool) []insights.TopKRow {
			t.Helper()
			req := insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
					TopK: insightsv1.TopKQuery_builder{
						Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
						Property:  proto.String("screenName"),
						Scope:     screen("cc_screen"),
						Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
						Limit:     proto.Int32(2),
					}.Build(),
					IncludeBots:       proto.Bool(bots),
					IncludeCookieless: proto.Bool(cookieless),
				}.Build(),
				TimeRange:   window,
				Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
			}.Build()
			q, err := insights.BuildTopKQuery(req, projectID)
			if err != nil {
				t.Fatalf("BuildTopKQuery: %v", err)
			}
			readsColumn(t, q.SQL(), "screen_name", "custom_properties['screenName']")
			rows, err := executor.QueryTopK(ctx, projectID, q)
			if err != nil {
				t.Fatalf("QueryTopK: %v", err)
			}
			return rows
		}
		row := func(v string, n float64) insights.TopKRow { return insights.TopKRow{DimensionValue: v, Value: n} }
		others := insights.TopKRow{DimensionValue: "$others", IsOthers: true, Value: 1}
		assertTopKRows(t, run(t, false, false), []insights.TopKRow{row("Home", 3), row("Cart", 2), others})
		assertTopKRows(t, run(t, true, false), []insights.TopKRow{row("Home", 4), row("Cart", 2), others})
		// A tie at 3 ranks by value, ascending.
		assertTopKRows(t, run(t, false, true), []insights.TopKRow{row("Cart", 3), row("Home", 3), others})
	})

	t.Run("funnel_breakdown", func(t *testing.T) {
		req := insightsv1.QueryRequest_builder{
			Spec: insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
				Events: []*insightsv1.EventQuery{
					insightsv1.EventQuery_builder{Event: screen("cc_screen"), Aggregation: total.Enum()}.Build(),
					insightsv1.EventQuery_builder{Event: screen("cc_buy"), Aggregation: total.Enum()}.Build(),
				},
				Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$appVersion")}.Build()},
			}.Build(),
			TimeRange: window,
		}.Build()
		q, err := insights.BuildFunnelCountsQuery(req, projectID, time.Now())
		if err != nil {
			t.Fatalf("BuildFunnelCountsQuery: %v", err)
		}
		readsColumn(t, q.SQL(), "e.app_version", "auto_properties['$appVersion']")
		rows, err := executor.QueryFunnel(ctx, projectID, q)
		if err != nil {
			t.Fatalf("QueryFunnel: %v", err)
		}
		got := map[string]float64{}
		for _, r := range rows {
			got[fmt.Sprintf("%s step %d", strings.Join(r.Breakdowns, ","), r.StepIndex)] = r.Value
		}
		want := map[string]float64{"2.0 step 0": 2, "2.0 step 1": 1, "1.9 step 0": 3, "1.9 step 1": 1}
		if len(got) != len(want) {
			t.Fatalf("funnel rows = %v, want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("funnel %s = %v, want %v (all: %v)", k, got[k], v, got)
			}
		}
	})

	t.Run("segmentation_filters", func(t *testing.T) {
		count := func(t *testing.T, property, value string) (float64, string) {
			t.Helper()
			filter := commonv1.PropertyFilter_builder{
				Property: proto.String(property),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String(value),
			}.Build()
			req := insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
					Events: []*insightsv1.EventQuery{
						insightsv1.EventQuery_builder{Event: screen("cc_screen"), Aggregation: total.Enum()}.Build(),
					},
					FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{filter}}.Build()},
				}.Build(),
				TimeRange:   window,
				Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
			}.Build()
			q, err := insights.BuildSegmentationQuery(req, projectID)
			if err != nil {
				t.Fatalf("BuildSegmentationQuery: %v", err)
			}
			n, err := executor.QueryScalar(ctx, projectID, q)
			if err != nil {
				t.Fatalf("QueryScalar: %v", err)
			}
			return n, q.SQL()
		}
		// TOTAL counts cookieless traffic too; the bot row stays out.
		if n, sql := count(t, "screenName", "Cart"); n != 3 {
			t.Errorf("cc_screen with screenName = Cart: %v, want 3", n)
		} else {
			readsColumn(t, sql, "screen_name", "custom_properties['screenName']")
		}
		if n, sql := count(t, "$appVersion", "1.9"); n != 4 {
			t.Errorf("cc_screen with $appVersion = 1.9: %v, want 4", n)
		} else {
			readsColumn(t, sql, "app_version", "auto_properties['$appVersion']")
		}
	})
}

// TestIntegrationCopiedKeysMatchTwinKeys runs each insight shape that reads an
// event property as text once over screenName and $appVersion, which read the
// columns ClickHouse copies them into, and once over twin keys that hold the
// same values in the same maps, and requires the same answer. A column that
// copied the wrong key fails it, and so would a query that read events through
// a subquery or CTE selecting *, which leaves a MATERIALIZED column out. Each
// shape also runs over a key no event holds and must answer differently there,
// so a shape that never reads the key cannot pass by matching itself.
func TestIntegrationCopiedKeysMatchTwinKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_copied_twins"
	day0 := time.Date(2024, 12, 2, 0, 0, 0, 0, time.UTC)
	window := commonv1.TimeRange_builder{
		From: timestamppb.New(day0),
		To:   timestamppb.New(day0.AddDate(0, 0, 14)),
	}.Build()

	// Each copied key, the twin that holds the same value on every event, a key
	// no event holds, and values the filters below compare with. The two keys
	// are set on different numbers of events, so a read of the other key's
	// column shows even where only presence counts.
	type probe struct{ key, value, sub, other string }
	pairs := []struct {
		probe
		twin, absent string
	}{
		{probe{"screenName", "Home", "om", "Cart"}, "screenNameTwin", "screenNameAbsent"},
		{probe{"$appVersion", "2.0", ".", "1.9"}, "$appVersionTwin", "$appVersionAbsent"},
	}

	variant := func(v any) chcol.Variant {
		switch v := v.(type) {
		case string:
			return chcol.NewVariantWithType(v, "String")
		case int64:
			return chcol.NewVariantWithType(v, "Int64")
		case float64:
			return chcol.NewVariantWithType(v, "Float64")
		case bool:
			return chcol.NewVariantWithType(v, "Bool")
		}
		t.Fatalf("no Variant type for %T", v)
		return chcol.Variant{}
	}
	const h, d = time.Hour, 24 * time.Hour
	seed := []struct {
		user, session, kind string
		at                  time.Duration
		screen, version     any // nil: the event holds neither that key nor its twin
		country             string
	}{
		{"u1", "s1", "cc_view", 10 * h, "Home", "2.0", "IN"},
		{"u1", "s1", "cc_view", 10*h + time.Minute, "Cart", "2.0", "IN"},
		{"u1", "s1", "cc_buy", 10*h + 2*time.Minute, "Cart", "2.0", "IN"},
		{"u1", "s2", "cc_view", d + 11*h, "Home", 2.1, "IN"},
		{"u2", "s3", "cc_view", 12 * h, "Home", "1.9", "US"},
		{"u2", "s3", "cc_view", 12*h + 5*time.Minute, "Settings", "1.9", "US"},
		{"u2", "s4", "cc_view", 7*d + 9*h, int64(42), "1.9", "US"},
		{"u2", "s4", "cc_buy", 7*d + 9*h + 3*time.Minute, int64(42), "1.9", "US"},
		{"u3", "s5", "cc_view", 13 * h, nil, int64(3), "DE"},
		{"u3", "s6", "cc_view", 2*d + 14*h, 1.5, int64(3), "DE"},
		{"u3", "s6", "cc_buy", 2*d + 14*h + 10*time.Minute, 1.5, int64(3), "DE"},
		{"u4", "s7", "cc_view", d + 15*h, true, "2.0", "IN"},
		{"u4", "s7", "cc_view", d + 15*h + time.Minute, "Home", nil, "IN"},
		{"u5", "s8", "cc_view", 3*d + 16*h, "Cart", nil, "US"},
	}
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	sessionIDs := map[string]string{} // a session's label: its UUID
	for _, e := range seed {
		if sessionIDs[e.session] == "" {
			sessionIDs[e.session] = uuid.NewString()
		}
		auto := map[string]chcol.Variant{"$country": variant(e.country)}
		custom := map[string]chcol.Variant{}
		if e.screen != nil {
			custom["screenName"], custom["screenNameTwin"] = variant(e.screen), variant(e.screen)
		}
		if e.version != nil {
			auto["$appVersion"], auto["$appVersionTwin"] = variant(e.version), variant(e.version)
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), projectID, e.user, e.kind, auto, custom, day0.Add(e.at), sessionIDs[e.session],
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	sum := insightsv1.AggregationType_AGGREGATION_TYPE_SUM
	kind := func(k string, filters ...*commonv1.PropertyFilter) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(k), Filters: filters}.Build()
	}
	step := func(ev *commonv1.EventFilter, agg insightsv1.AggregationType, property string) *insightsv1.EventQuery {
		q := insightsv1.EventQuery_builder{Event: ev, Aggregation: agg.Enum()}.Build()
		if property != "" {
			q.SetAggregationProperty(property)
		}
		return q
	}
	filter := func(key string, op commonv1.FilterOperator, value string) *commonv1.PropertyFilter {
		f := commonv1.PropertyFilter_builder{Property: proto.String(key), Operator: op.Enum()}.Build()
		if value != "" {
			f.SetValue(value)
		}
		return f
	}
	filterIn := func(key string, op commonv1.FilterOperator, values ...string) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{Property: proto.String(key), Operator: op.Enum(), Values: values}.Build()
	}
	groups := func(filters ...*commonv1.PropertyFilter) []*insightsv1.FilterGroup {
		return []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: filters}.Build()}
	}
	breakdown := func(key string) []*insightsv1.Breakdown {
		return []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String(key)}.Build()}
	}
	request := func(spec insightsv1.InsightQuerySpec_builder) *insightsv1.QueryRequest {
		return insightsv1.QueryRequest_builder{
			Spec:        spec.Build(),
			TimeRange:   window,
			Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		}.Build()
	}
	session := func(metric insightsv1.SessionMetric, key string) *insightsv1.QueryRequest {
		return request(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Session:     insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
			Breakdowns:  breakdown(key),
		})
	}

	shapes := []struct {
		name  string
		build func(p probe) *insightsv1.QueryRequest
	}{
		{"trends_breakdown", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events:      []*insightsv1.EventQuery{step(kind("cc_view"), total, "")},
				Breakdowns:  breakdown(p.key),
			})
		}},
		{"trends_multi_event_breakdown", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events: []*insightsv1.EventQuery{
					step(kind("cc_view"), total, ""),
					step(kind("cc_buy"), insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, ""),
				},
				Breakdowns: breakdown(p.key),
			})
		}},
		{"trends_event_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events: []*insightsv1.EventQuery{
					step(kind("cc_view", filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, p.value)), total, ""),
				},
			})
		}},
		// A numeric aggregate parses the key's text, so it reads the column too.
		{"trends_sum", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events:      []*insightsv1.EventQuery{step(kind("cc_view"), sum, p.key)},
			})
		}},
		{"session_breakdown", func(p probe) *insightsv1.QueryRequest {
			return session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, p.key)
		}},
		{"session_entry", func(p probe) *insightsv1.QueryRequest {
			return session(insightsv1.SessionMetric_SESSION_METRIC_ENTRY, p.key)
		}},
		{"session_exit", func(p probe) *insightsv1.QueryRequest {
			return session(insightsv1.SessionMetric_SESSION_METRIC_EXIT, p.key)
		}},
		{"session_filter", func(p probe) *insightsv1.QueryRequest {
			req := session(insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION, "$country")
			req.GetSpec().SetFilterGroups(groups(filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, p.value)))
			return req
		}},
		{"session_stats_scope", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
				Session: insightsv1.SessionQuery_builder{
					Metrics: []insightsv1.SessionMetric{
						insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
						insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
						insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
					},
					Scope: kind("cc_view", filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, p.value)),
				}.Build(),
			})
		}},
		{"funnel_breakdown", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
				Events:      []*insightsv1.EventQuery{step(kind("cc_view"), total, ""), step(kind("cc_buy"), total, "")},
				Breakdowns:  breakdown(p.key),
			})
		}},
		{"funnel_timing_breakdown", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType:       insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
				Events:            []*insightsv1.EventQuery{step(kind("cc_view"), total, ""), step(kind("cc_buy"), total, "")},
				Breakdowns:        breakdown(p.key),
				IncludeStepTiming: proto.Bool(true),
			})
		}},
		{"funnel_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType:  insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
				Events:       []*insightsv1.EventQuery{step(kind("cc_view"), total, ""), step(kind("cc_buy"), total, "")},
				FilterGroups: groups(filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_IS_SET, "")),
			})
		}},
		{"retention_breakdown", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
				Events:      []*insightsv1.EventQuery{step(kind("cc_view"), total, ""), step(kind("cc_view"), total, "")},
				Breakdowns:  breakdown(p.key),
			})
		}},
		{"retention_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType:  insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
				Events:       []*insightsv1.EventQuery{step(kind("cc_view"), total, ""), step(kind("cc_view"), total, "")},
				FilterGroups: groups(filterIn(p.key, commonv1.FilterOperator_FILTER_OPERATOR_IN, p.value, p.other)),
			})
		}},
		{"top_k_property", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
				TopK: insightsv1.TopKQuery_builder{
					Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
					Property:  proto.String(p.key),
					Scope:     kind("cc_view"),
					Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
					Limit:     proto.Int32(2),
				}.Build(),
			})
		}},
		// Ranks event kinds by the key parsed as a number, which reads the column.
		{"top_k_sum_metric", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
				TopK: insightsv1.TopKQuery_builder{
					Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
					Metric:         sum.Enum(),
					MetricProperty: proto.String(p.key),
				}.Build(),
			})
		}},
		{"top_k_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
				TopK: insightsv1.TopKQuery_builder{
					Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
					Metric:    total.Enum(),
				}.Build(),
				FilterGroups: groups(filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS, p.sub)),
			})
		}},
		{"user_flow_property_nodes", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
				UserFlow: insightsv1.UserFlowQuery_builder{
					NodeKind:     insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(),
					NodeProperty: proto.String(p.key),
					Scope:        kind("cc_view"),
				}.Build(),
			})
		}},
		{"user_flow_scope_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
				UserFlow: insightsv1.UserFlowQuery_builder{
					Scope: kind("", filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS, p.value)),
				}.Build(),
			})
		}},
		{"map_filter", func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType:  insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
				Map:          &insightsv1.MapQuery{},
				FilterGroups: groups(filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, p.value)),
			})
		}},
	}
	// Segmentation, once per string operator.
	for _, op := range []struct {
		name   string
		filter func(p probe) *commonv1.PropertyFilter
	}{
		{"equals", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, p.value)
		}},
		{"not_equals", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS, p.value)
		}},
		{"contains", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS, p.sub)
		}},
		{"not_contains", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS, p.sub)
		}},
		{"in", func(p probe) *commonv1.PropertyFilter {
			return filterIn(p.key, commonv1.FilterOperator_FILTER_OPERATOR_IN, p.value, p.other)
		}},
		{"not_in", func(p probe) *commonv1.PropertyFilter {
			return filterIn(p.key, commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN, p.value)
		}},
		{"is_set", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_IS_SET, "")
		}},
		{"is_not_set", func(p probe) *commonv1.PropertyFilter {
			return filter(p.key, commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET, "")
		}},
	} {
		shapes = append(shapes, struct {
			name  string
			build func(p probe) *insightsv1.QueryRequest
		}{"segmentation_" + op.name, func(p probe) *insightsv1.QueryRequest {
			return request(insightsv1.InsightQuerySpec_builder{
				InsightType:  insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
				Events:       []*insightsv1.EventQuery{step(kind("cc_view"), total, "")},
				FilterGroups: groups(op.filter(p)),
			})
		}})
	}

	// answer runs the shape over key and returns its result with key renamed
	// to name, so answers over different keys differ only in their values. Rows
	// compare in any order: row order is not what this test checks.
	answer := func(t *testing.T, build func(p probe) *insightsv1.QueryRequest, p probe, key, name string) any {
		t.Helper()
		p.key = key
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, build(p), time.Now())
		if err != nil {
			t.Fatalf("ExecuteQuery over %s: %v", key, err)
		}
		raw, err := protojson.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		raw = bytes.ReplaceAll(raw, []byte(strconv.Quote(key)), []byte(strconv.Quote(name)))
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return sortedJSON(t, v)
	}
	for _, pair := range pairs {
		for _, shape := range shapes {
			t.Run(pair.key+"/"+shape.name, func(t *testing.T) {
				got := answer(t, shape.build, pair.probe, pair.key, pair.key)
				want := answer(t, shape.build, pair.probe, pair.twin, pair.key)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("over %s:\n  %v\nover its twin %s, which holds the same values:\n  %v", pair.key, got, pair.twin, want)
				}
				if none := answer(t, shape.build, pair.probe, pair.absent, pair.key); reflect.DeepEqual(want, none) {
					t.Errorf("answers over %s and over %s, which no event holds, are the same: %v", pair.twin, pair.absent, none)
				}
			})
		}
	}
}

// sortedJSON sorts every array in v, a decoded JSON value, by its elements'
// JSON, so two answers compare as sets of rows.
func sortedJSON(t *testing.T, v any) any {
	t.Helper()
	switch v := v.(type) {
	case []any:
		keys := make([]string, len(v))
		for i := range v {
			v[i] = sortedJSON(t, v[i])
			b, err := json.Marshal(v[i])
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			keys[i] = string(b)
		}
		order := make([]int, len(v))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int { return strings.Compare(keys[a], keys[b]) })
		out := make([]any, len(v))
		for i, j := range order {
			out[i] = v[j]
		}
		return out
	case map[string]any:
		for k := range v {
			v[k] = sortedJSON(t, v[k])
		}
	}
	return v
}
