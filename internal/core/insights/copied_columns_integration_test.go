package insights_test

import (
	"context"
	"fmt"
	"strings"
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
		q, err := insights.BuildFunnelCountsQuery(req, projectID)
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
