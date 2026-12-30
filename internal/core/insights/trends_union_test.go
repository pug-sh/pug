package insights_test

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"

	"github.com/pug-sh/pug/internal/core/insights"
)

// orderIDs returns n distinct ids of 36 characters, shaped like UUIDs.
func orderIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
	}
	return ids
}

// inFilter is one filter group keeping the events whose property is one of values.
func inFilter(property string, values []string) []*insightsv1.FilterGroup {
	return []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
		Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String(property),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
			Values:   values,
		}.Build()},
	}.Build()}
}

// unionEvents returns n events counted in total, the first of any kind and the others of kinds
// k1, k2 and so on: a chart of two or more of them reads one branch per event.
func unionEvents(n int) []*insightsv1.EventQuery {
	events := make([]*insightsv1.EventQuery, n)
	for i := range events {
		kind := ""
		if i > 0 {
			kind = fmt.Sprintf("k%d", i)
		}
		events[i] = eventRow(kind, insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
	}
	return events
}

// trendsChart charts events by day over a week, filtered by groups.
func trendsChart(events []*insightsv1.EventQuery, groups []*insightsv1.FilterGroup) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType:  insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:       events,
			FilterGroups: groups,
		}.Build(),
		TimeRange:   timeRange("2024-01-01T00:00:00Z", "2024-01-08T00:00:00Z"),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

func mustBuildTrends(t *testing.T, req *insightsv1.QueryRequest) insights.TrendsQuery {
	t.Helper()
	q, err := insights.BuildTrendsQuery(req, "proj_123")
	if err != nil {
		t.Fatalf("BuildTrendsQuery: %v", err)
	}
	return q
}

// A chart with one branch per event holds its top-level filter once, in the rows every branch
// reads, as a chart of one event does: its SQL names the filter's property as often, and the
// filter adds as many args.
func TestTrendsUnionHoldsFilterOnce(t *testing.T) {
	filter := inFilter("order_id", orderIDs(1000))
	events := unionEvents(10)
	one, oneBare := mustBuildTrends(t, trendsChart(events[:1], filter)), mustBuildTrends(t, trendsChart(events[:1], nil))
	all, allBare := mustBuildTrends(t, trendsChart(events, filter)), mustBuildTrends(t, trendsChart(events, nil))

	const key = "'order_id'"
	if got, want := strings.Count(all.SQL(), key), strings.Count(one.SQL(), key); want == 0 || got != want {
		t.Errorf("10 events name the filter's property %d times, want %d, as one event does", got, want)
	}
	filterArgs := len(one.Args()) - len(oneBare.Args())
	if filterArgs < 1000 {
		t.Fatalf("the filter adds %d args to one event, want at least its 1000 values", filterArgs)
	}
	if got := len(all.Args()) - len(allBare.Args()); got != filterArgs {
		t.Errorf("the filter adds %d args to 10 events, want %d, as to one", got, filterArgs)
	}
}

// A chart reads events in one scan while each of its events has one series, and in a branch per event once one of them
// has a series per kind.
func TestTrendsBranchOnlyForASeriesPerKind(t *testing.T) {
	const total = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	for _, c := range []struct {
		name     string
		events   []*insightsv1.EventQuery
		branches int
	}{
		{"every kind together, before an event", []*insightsv1.EventQuery{together(eventRow("", total)), eventRow("k1", total)}, 0},
		{"every kind together, after an event", []*insightsv1.EventQuery{eventRow("k1", total), together(eventRow("", total))}, 0},
		{"every kind apart", []*insightsv1.EventQuery{eventRow("", total), eventRow("k1", total)}, 2},
		{"every kind together and apart", []*insightsv1.EventQuery{together(eventRow("", total)), eventRow("", total)}, 2},
	} {
		sql := mustBuildTrends(t, trendsChart(c.events, nil)).SQL()
		if n := strings.Count(sql, "FROM filtered"); n != c.branches {
			t.Errorf("%s: %d branches, want %d:\n%s", c.name, n, c.branches, sql)
		}
	}
}

// Each branch keeps what differs by event: its kind, and the cookieless exclusion its aggregation
// asks for, which only a UNIQUE_USERS event has here. The bot exclusion is the chart's, applied
// once for every branch, and the ORDER BY sorts the rows of every branch.
func TestTrendsUnionBranchConditions(t *testing.T) {
	const cookieless = "NOT startsWith(distinct_id, 'cookieless-')"
	events := []*insightsv1.EventQuery{
		eventRow("", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL),
		eventRow("k1", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS),
	}
	for _, bots := range []bool{false, true} {
		req := trendsChart(events, nil)
		req.GetSpec().SetIncludeBots(bots)
		sql := mustBuildTrends(t, req).SQL()

		second := strings.Index(sql, "CAST(1 AS Int32) AS event_index")
		if second < 0 {
			t.Fatalf("include_bots %v: no second branch:\n%s", bots, sql)
		}
		if n := strings.Count(sql, cookieless); n != 1 || strings.Index(sql, cookieless) < second {
			t.Errorf("include_bots %v: the cookieless exclusion %d times, want once, in the second branch:\n%s", bots, n, sql)
		}
		want := 1
		if bots {
			want = 0
		}
		if got := strings.Count(sql, "bot = 0"); got != want {
			t.Errorf("include_bots %v: the bot exclusion %d times, want %d:\n%s", bots, got, want, sql)
		}
		if !strings.Contains(sql, "\nFROM branches\nORDER BY t ASC, event_kind ASC, event_index ASC") {
			t.Errorf("include_bots %v: no ORDER BY over every branch:\n%s", bots, sql)
		}
	}
}
