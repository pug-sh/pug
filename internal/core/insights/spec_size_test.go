package insights_test

import (
	"errors"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func TestCheckSpecSize(t *testing.T) {
	tests := []struct {
		name string
		spec *insightsv1.InsightQuerySpec
		want string // the refusal, or "" for none
	}{
		{name: "none"},
		{name: "exactly 256 KiB", spec: insightstest.OfSize(insights.MaxSpecBytes)},
		{name: "a byte over", spec: insightstest.OfSize(insights.MaxSpecBytes + 1), want: "the query is larger than 256 KiB; use fewer events, filters or values"},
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

// Both stand for a request every rule accepts, so that its size alone is what an
// entry point refuses.
func TestLargeSpecsBreakNoRule(t *testing.T) {
	spec := insightstest.OverMaxSize()
	if err := protovalidate.Validate(spec); err != nil {
		t.Errorf("OverMaxSize breaks a rule: %v", err)
	}
	if size := proto.Size(spec); size <= insights.MaxSpecBytes {
		t.Errorf("OverMaxSize is %d bytes, want over %d", size, insights.MaxSpecBytes)
	}

	spec = insightstest.OfSize(insights.MaxSpecBytes)
	if size := proto.Size(spec); size != insights.MaxSpecBytes {
		t.Errorf("OfSize is %d bytes, want %d", size, insights.MaxSpecBytes)
	}
	spec.SetNestBreakdowns(true)
	if err := protovalidate.Validate(spec); err != nil {
		t.Errorf("OfSize breaks a rule: %v", err)
	}
}
