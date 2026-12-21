// Package insightstest builds insight query specs for other packages' tests.
package insightstest

import (
	"strings"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// OverMaxSize is a trends spec that breaks no rule and is larger than 256 KiB:
// one event whose filter holds 300 values of 1,000 characters.
func OverMaxSize() *insightsv1.InsightQuerySpec {
	values := make([]string, 300)
	for i := range values {
		values[i] = strings.Repeat("v", 1000)
	}
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{
				Kind: proto.String("view"),
				Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
					Property: proto.String("plan"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
					Values:   values,
				}.Build()},
			}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
	}.Build()
}
