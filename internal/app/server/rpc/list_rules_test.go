package rpc

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

var listRuleDay = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func eventOn(kind string) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build()
}

// trendsQuery returns a valid query of one event over a week by the day, with set
// applied to its spec.
func trendsQuery(set func(spec *insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{eventOn("a")},
	}.Build()
	set(spec)
	return insightsv1.QueryRequest_builder{
		Spec: spec,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(listRuleDay),
			To:   timestamppb.New(listRuleDay.AddDate(0, 0, 7)),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

func breakdownsOf(props ...string) []*insightsv1.Breakdown {
	out := make([]*insightsv1.Breakdown, len(props))
	for i, p := range props {
		out[i] = insightsv1.Breakdown_builder{Property: proto.String(p)}.Build()
	}
	return out
}

// brokenRules lists err's violations as "path: rule", the path without list
// indexes, or just the rule for one on the validated message itself.
func brokenRules(err error) []string {
	vErr, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !ok {
		if err != nil {
			return []string{err.Error()}
		}
		return nil
	}
	out := make([]string, len(vErr.Violations))
	for i, v := range vErr.Violations {
		out[i] = v.Proto.GetRuleId()
		if path := fieldPathString(v.Proto.GetField()); path != "" {
			out[i] = path + ": " + out[i]
		}
	}
	return out
}

// The rule that breakdown properties are unique is a message rule, so it runs
// before the list's max_items and sees a list of any length. It has to cost time
// in proportion to the list: comparing every pair of 100,000 breakdowns takes
// hours, and of 20,000 minutes.
func TestBreakdownsUniqueRuleIsLinear(t *testing.T) {
	// The validator compiles a message's rules on first use; do it off the clock.
	_ = protovalidate.Validate(trendsQuery(func(*insightsv1.InsightQuerySpec) {}))
	tests := []struct {
		name   string
		n      int
		opts   []protovalidate.ValidationOption
		within time.Duration
	}{
		{name: "first broken rule", n: 100_000, opts: []protovalidate.ValidationOption{protovalidate.WithFailFast()}, within: time.Second},
		{name: "every broken rule", n: 20_000, within: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props := make([]string, tt.n)
			for i := range props {
				props[i] = fmt.Sprintf("p%d", i)
			}
			req := trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetBreakdowns(breakdownsOf(props...)) })
			done := make(chan error, 1)
			go func() { done <- protovalidate.Validate(req, tt.opts...) }()
			select {
			case err := <-done:
				if got, want := brokenRules(err), []string{"spec.breakdowns: repeated.max_items"}; !slices.Equal(got, want) {
					t.Fatalf("%d breakdowns broke %q, want %q", tt.n, got, want)
				}
			case <-time.After(tt.within):
				t.Fatalf("validating %d breakdowns took over %v", tt.n, tt.within)
			}
		})
	}
}

// Within the cap the rule still finds a repeated property, wherever it sits.
func TestBreakdownsMustBeUnique(t *testing.T) {
	const rule = "spec: insight_query_spec.unique_breakdown_properties"
	tests := []struct {
		name  string
		props []string
		want  []string
	}{
		{name: "five distinct", props: []string{"$country", "$browser", "$os", "$device_type", "$city"}},
		{name: "first and last repeat", props: []string{"$country", "$browser", "$os", "$device_type", "$country"}, want: []string{rule}},
		{name: "neighbours repeat", props: []string{"$browser", "$os", "$os"}, want: []string{rule}},
		{name: "two alone", props: []string{"$os", "$os"}, want: []string{rule}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetBreakdowns(breakdownsOf(tt.props...)) })
			if got := brokenRules(protovalidate.Validate(req)); !slices.Equal(got, tt.want) {
				t.Errorf("breakdowns %q broke %q, want %q", tt.props, got, tt.want)
			}
		})
	}
}
