package insights_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Only a funnel with two steps that one event could fit goes by places. Every other keeps the statement that takes
// each event as it comes, which is faster.
func TestFunnelGoesByPlacesOnlyWhereStepsCanShareAnEvent(t *testing.T) {
	const (
		is             = commonv1.FilterOperator_FILTER_OPERATOR_EQUALS
		isNot          = commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS
		contains       = commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS
		doesNotContain = commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS
		isSet          = commonv1.FilterOperator_FILTER_OPERATOR_IS_SET
		isNotSet       = commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET
		oneOf          = commonv1.FilterOperator_FILTER_OPERATOR_IN
		noneOf         = commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN
		below          = commonv1.FilterOperator_FILTER_OPERATOR_LT
		profile        = commonv1.PropertySource_PROPERTY_SOURCE_PROFILE
	)
	where := func(property string, op commonv1.FilterOperator, values ...string) *commonv1.PropertyFilter {
		f := commonv1.PropertyFilter_builder{Property: proto.String(property), Operator: op.Enum()}.Build()
		switch {
		case op == oneOf || op == noneOf:
			f.SetValues(values)
		case len(values) == 1:
			f.SetValue(values[0])
		}
		return f
	}
	ofPeople := func(f *commonv1.PropertyFilter) *commonv1.PropertyFilter {
		f.SetSource(profile)
		return f
	}
	view := func(filters ...*commonv1.PropertyFilter) *insightsv1.EventQuery {
		return funnelStep("page_view", filters...)
	}

	for _, tc := range []struct {
		name  string
		steps []*insightsv1.EventQuery
		share bool
	}{
		{"two kinds", []*insightsv1.EventQuery{view(), funnelStep("purchase")}, false},
		{"three kinds", []*insightsv1.EventQuery{view(), funnelStep("click"), funnelStep("purchase")}, false},
		{"one step", []*insightsv1.EventQuery{view()}, false},
		{"the same kind", []*insightsv1.EventQuery{view(), view()}, true},
		{"the same kind with another between", []*insightsv1.EventQuery{view(), funnelStep("click"), view()}, true},
		{"any kind", []*insightsv1.EventQuery{view(), funnelStep("", where("plan", is, "pro"))}, true},
		{"all, then some", []*insightsv1.EventQuery{view(), view(where("$url", is, "/pricing"))}, true},
		{"two properties", []*insightsv1.EventQuery{view(where("plan", is, "pro")), view(where("$url", is, "/pricing"))}, true},
		{"two values", []*insightsv1.EventQuery{view(where("$url", is, "/")), view(where("$url", is, "/pricing"))}, false},
		{"the same value", []*insightsv1.EventQuery{view(where("$url", is, "/")), view(where("$url", is, "/"))}, true},
		{"two values, beside another filter", []*insightsv1.EventQuery{view(where("plan", is, "pro"), where("$url", is, "/")), view(where("$url", is, "/pricing"))}, false},
		{"two values of two people", []*insightsv1.EventQuery{view(ofPeople(where("plan", is, "pro"))), view(ofPeople(where("plan", is, "free")))}, true},
		{"a value and its opposite", []*insightsv1.EventQuery{view(where("$url", is, "/")), view(where("$url", isNot, "/"))}, false},
		{"a value and another's opposite", []*insightsv1.EventQuery{view(where("$url", is, "/")), view(where("$url", isNot, "/pricing"))}, true},
		{"a value without the text", []*insightsv1.EventQuery{view(where("$url", is, "/")), view(where("$url", contains, "pricing"))}, false},
		{"a value with the text", []*insightsv1.EventQuery{view(where("$url", is, "/pricing")), view(where("$url", contains, "pricing"))}, true},
		{"a text and its opposite", []*insightsv1.EventQuery{view(where("$url", doesNotContain, "pricing")), view(where("$url", contains, "/pricing"))}, false},
		{"a text and a longer one's opposite", []*insightsv1.EventQuery{view(where("$url", doesNotContain, "/pricing")), view(where("$url", contains, "pricing"))}, true},
		{"set or not", []*insightsv1.EventQuery{view(where("plan", isNotSet)), view(where("plan", isSet))}, false},
		{"a value or none", []*insightsv1.EventQuery{view(where("plan", isNotSet)), view(where("plan", is, "pro"))}, false},
		{"lists apart", []*insightsv1.EventQuery{view(where("plan", oneOf, "free", "pro")), view(where("plan", oneOf, "team"))}, false},
		{"lists that meet", []*insightsv1.EventQuery{view(where("plan", oneOf, "free", "pro")), view(where("plan", oneOf, "team", "pro"))}, true},
		{"a list and its opposite", []*insightsv1.EventQuery{view(where("plan", oneOf, "free", "pro")), view(where("plan", noneOf, "pro", "free"))}, false},
		{"a list and part of its opposite", []*insightsv1.EventQuery{view(where("plan", oneOf, "free", "pro")), view(where("plan", noneOf, "pro"))}, true},
		{"numbers", []*insightsv1.EventQuery{view(where("seats", below, "5")), view(where("seats", is, "8"))}, true},
		{"a saved event and a kind that isn't in it", []*insightsv1.EventQuery{signedUp(), funnelStep("purchase")}, false},
		{"the kind of its second event, then a saved event", []*insightsv1.EventQuery{funnelStep("account_created"), signedUp()}, true},
		{"a saved event, then the kind of its second event", []*insightsv1.EventQuery{signedUp(), funnelStep("account_created")}, true},
		{"a saved event and a page that isn't in it", []*insightsv1.EventQuery{view(where("$pathname", is, "/pricing"), where("plan", is, "free")), signedUp()}, false},
		{"a saved event and one of its pages", []*insightsv1.EventQuery{view(where("$pathname", is, "/welcome")), signedUp()}, true},
		{"a saved event twice", []*insightsv1.EventQuery{signedUp(), signedUp()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := funnelReq(0, tc.steps...)
			counts, err := insights.BuildFunnelCountsQuery(req, "acme", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			times, err := insights.BuildFunnelTimingQuery(req, "acme", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			for query, sql := range map[string]string{"counts": counts.SQL(), "times": times.SQL()} {
				if got := strings.Contains(sql, "AS places"); got != tc.share {
					t.Errorf("%s go by places: %t, want %t", query, got, tc.share)
				}
			}
		})
	}
}
