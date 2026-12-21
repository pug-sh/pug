package insights_test

import (
	"errors"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// specOfSize is a trends spec of exactly n bytes, padded in one filter value.
func specOfSize(t *testing.T, n int) *insightsv1.InsightQuerySpec {
	t.Helper()
	filter := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String(""),
	}.Build()
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("view"), Filters: []*commonv1.PropertyFilter{filter}}.Build(),
		}.Build()},
	}.Build()
	// A step can grow the length prefixes around the value; the next one
	// settles them.
	for range 5 {
		size := proto.Size(spec)
		if size == n {
			return spec
		}
		filter.SetValue(strings.Repeat("v", len(filter.GetValue())+n-size))
	}
	t.Fatalf("no spec of %d bytes", n)
	return nil
}

func TestCheckSpecSize(t *testing.T) {
	tests := []struct {
		name string
		spec *insightsv1.InsightQuerySpec
		want string // the refusal, or "" for none
	}{
		{name: "none"},
		{name: "exactly 256 KiB", spec: specOfSize(t, insights.MaxSpecBytes)},
		{name: "a byte over", spec: specOfSize(t, insights.MaxSpecBytes+1), want: "the query is larger than 256 KiB; use fewer events, filters or values"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := insights.CheckSpecSize(tt.spec)
			if tt.want == "" {
				if err != nil {
					t.Errorf("CheckSpecSize = %v, want nil", err)
				}
				return
			}
			if invalid, ok := errors.AsType[*insights.InvalidQueryError](err); !ok || invalid.Message != tt.want {
				t.Errorf("CheckSpecSize = %v, want an InvalidQueryError %q", err, tt.want)
			}
		})
	}
}

// OverMaxSize stands for a request every rule accepts, so that its size alone is
// what an entry point refuses.
func TestOverMaxSizeBreaksNoRule(t *testing.T) {
	spec := insightstest.OverMaxSize()
	if err := protovalidate.Validate(spec); err != nil {
		t.Errorf("OverMaxSize breaks a rule: %v", err)
	}
	if size := proto.Size(spec); size <= insights.MaxSpecBytes {
		t.Errorf("OverMaxSize is %d bytes, want over %d", size, insights.MaxSpecBytes)
	}
}
