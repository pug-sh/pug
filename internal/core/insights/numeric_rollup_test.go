package insights

import (
	"testing"

	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// TestAggregationsReadNumbersThroughChq pins the raw aggregations to chq's two
// reads of a number, the ones the numeric rollup's view reads each map value
// with, so the rollup and raw parse a value alike (numeric-rollup.md, section
// 1). A site that reads its number some other way, such as from the typed
// slots, fails it.
func TestAggregationsReadNumbersThroughChq(t *testing.T) {
	if got, want := chq.VariantTextExpr("v"), "ifNull(CAST(v AS Nullable(String)), '')"; got != want {
		t.Errorf("VariantTextExpr(v) = %s, want %s", got, want)
	}
	if got, want := chq.NumberExpr("x"), "toFloat64OrNull(x)"; got != want {
		t.Errorf("NumberExpr(x) = %s, want %s", got, want)
	}
	if got, want := chq.PropertyExpr("dur"), chq.VariantTextExpr("custom_properties['dur']"); got != want {
		t.Errorf("PropertyExpr(dur) = %s, want %s", got, want)
	}

	num := chq.NumberExpr(chq.PropertyExpr("dur"))
	kind := chq.Eq("kind", "play")
	for _, tc := range []struct {
		agg insightsv1.AggregationType
		// fn is the raw aggregate; partial is top K's first partial.
		fn, partial string
	}{
		{insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "sum", "sum"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "avg", "sum"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_MIN, "min", "min"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_MAX, "max", "max"},
	} {
		t.Run(tc.agg.String(), func(t *testing.T) {
			expr, err := aggregationExpr(tc.agg, "dur")
			if err != nil {
				t.Fatal(err)
			}
			if want := "ifNull(" + tc.fn + "(" + num + "), 0)"; expr != want {
				t.Errorf("aggregationExpr = %s, want %s", expr, want)
			}

			exprIf, _, err := aggregationExprIf(kind, tc.agg, "dur")
			if err != nil {
				t.Fatal(err)
			}
			if want := "ifNull(" + tc.fn + "If(" + num + ", " + kind.SQL() + "), 0)"; exprIf != want {
				t.Errorf("aggregationExprIf = %s, want %s", exprIf, want)
			}

			parts, err := topKMetricPartsFor(insightsv1.TopKQuery_builder{
				Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
				Metric:         tc.agg.Enum(),
				MetricProperty: proto.String("dur"),
			}.Build(), "")
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.partial + "(" + num + ")"; parts.partials[0].expr != want {
				t.Errorf("top K partial = %s, want %s", parts.partials[0].expr, want)
			}
		})
	}
}
