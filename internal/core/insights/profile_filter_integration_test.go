package insights_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// A filter on a person's property and its opposite share everybody out between them. Somebody
// without the property is on the side of "is not", with a profile or without one. Whoever changed
// is on the side of what they are now, before ClickHouse merges their older row away. An anonymous
// id is on the side of the person it was linked to last, and one that is somebody's external id too
// on the side of whoever the charts count it for.
func TestIntegrationProfileFilterAndItsOpposite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_profile_opposites"
	seedPlans(ctx, t, ch, projectID)

	ask := func(t *testing.T, spec *insightsv1.InsightQuerySpec, filter *commonv1.PropertyFilter) *insightsv1.QueryResponse {
		t.Helper()
		if filter != nil {
			filter.SetProperty("plan")
			filter.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)
			spec.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{filter}}.Build()})
		}
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
			Spec: spec, TimeRange: timeRange("2024-01-01T00:00:00Z", "2024-01-03T00:00:00Z"),
			Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		}.Build(), time.Now())
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		return resp
	}

	// Who each condition keeps, with how many visits: a ranking of people names them.
	onPro := []string{"joined 3", "pro 6"}
	unknown := []string{"a-gone 1", "anon-deleted 1", "anon-visitor 1", "cookieless-visitor 1", "deleted 1", "deleted@example.com 1", "none 3"}
	onFree := []string{"a-guest 2", "free 3", "left 3", "z-guest 1"}
	notOnPro := slices.Concat(onFree, unknown)
	for _, tc := range []struct {
		name     string
		operator commonv1.FilterOperator
		value    string
		values   []string
		want     []string
	}{
		{name: "is", operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS, value: "pro", want: onPro},
		{name: "is not", operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS, value: "pro", want: notOnPro},
		{name: "contains", operator: commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS, value: "pr", want: onPro},
		{name: "does not contain", operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS, value: "pr", want: notOnPro},
		{name: "is one of", operator: commonv1.FilterOperator_FILTER_OPERATOR_IN, values: []string{"pro", "team"}, want: onPro},
		{name: "is none of", operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN, values: []string{"pro", "team"}, want: notOnPro},
		{name: "is set", operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET, want: slices.Concat(onFree, onPro)},
		{name: "is not set", operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET, want: unknown},
		// An empty value in a list stands for whoever has none.
		{name: "is one of nothing or", operator: commonv1.FilterOperator_FILTER_OPERATOR_IN, values: []string{"", "pro"},
			want: slices.Concat(onPro, unknown)},
		{name: "is none of nothing or", operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN, values: []string{"", "pro"},
			want: onFree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := ask(t, insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
				TopK: insightsv1.TopKQuery_builder{
					Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
					Limit:     proto.Int32(50),
					Scope:     commonv1.EventFilter_builder{Kind: proto.String("visit")}.Build(),
				}.Build(),
				IncludeCookieless: proto.Bool(true),
			}.Build(), commonv1.PropertyFilter_builder{Operator: tc.operator.Enum(), Value: proto.String(tc.value), Values: tc.values}.Build())
			var got []string
			for _, row := range resp.GetTopK().GetRows() {
				got = append(got, fmt.Sprintf("%s %v", row.GetDimensionValue(), row.GetValue()))
			}
			slices.Sort(got)
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(got, want) {
				t.Errorf("keeps %v, want %v", got, want)
			}
		})
	}

	// The two add up in every kind of chart, with and without cookieless visitors. A total counts
	// their events either way.
	trend := func(aggregation insightsv1.AggregationType) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:      []*insightsv1.EventQuery{eventRow("visit", aggregation)},
		}.Build()
	}
	visitThenPurchase := func(kind insightsv1.InsightType, measure insightsv1.RetentionMeasure) *insightsv1.InsightQuerySpec {
		total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		return insightsv1.InsightQuerySpec_builder{
			InsightType:      kind.Enum(),
			Events:           []*insightsv1.EventQuery{eventRow("visit", total), eventRow("purchase", total)},
			RetentionMeasure: measure.Enum(),
		}.Build()
	}
	finished := func(resp *insightsv1.QueryResponse) float64 {
		return resp.GetFunnel().GetSeries()[0].GetSteps()[1].GetTotal()
	}
	cameBack := func(resp *insightsv1.QueryResponse) float64 {
		visitors := resp.GetRetention().GetSeries()[0].GetCohorts()[0]
		return visitors.GetCohortSize() * visitors.GetPoints()[0].GetValue() / 100
	}
	came := func(resp *insightsv1.QueryResponse) float64 {
		return float64(resp.GetRetention().GetOverall().GetPersonCount())
	}
	for _, tc := range []struct {
		name                     string
		spec                     *insightsv1.InsightQuerySpec
		number                   func(*insightsv1.QueryResponse) float64
		cookieless               bool
		everybody, pro, notOnPro float64
	}{
		{"visits", trend(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), sumTrendsValues, false, 27, 9, 18},
		{"visits", trend(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), sumTrendsValues, true, 27, 9, 18},
		{"visitors", trend(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), sumTrendsValues, false, 26, 9, 17},
		{"visitors", trend(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), sumTrendsValues, true, 27, 9, 18},
		{"funnel", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, 0), finished, false, 12, 2, 10},
		{"funnel", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, 0), finished, true, 13, 2, 11},
		{"retention", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_RETENTION, 0), cameBack, false, 12, 2, 10},
		{"retention", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_RETENTION, 0), cameBack, true, 13, 2, 11},
		{"retention per person", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_RETENTION, insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON), came, false, 12, 2, 10},
		{"retention per person", visitThenPurchase(insightsv1.InsightType_INSIGHT_TYPE_RETENTION, insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON), came, true, 13, 2, 11},
	} {
		name := tc.name
		if tc.cookieless {
			name += " with cookieless visitors"
		}
		t.Run(name, func(t *testing.T) {
			tc.spec.SetIncludeCookieless(tc.cookieless)
			everybody := tc.number(ask(t, tc.spec, nil))
			pro := tc.number(ask(t, tc.spec, commonv1.PropertyFilter_builder{
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("pro"),
			}.Build()))
			notOnPro := tc.number(ask(t, tc.spec, commonv1.PropertyFilter_builder{
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS.Enum(), Value: proto.String("pro"),
			}.Build()))
			if everybody != tc.everybody || pro != tc.pro || notOnPro != tc.notOnPro {
				t.Errorf("%v = %v on pro + %v not on pro, want %v = %v + %v", everybody, pro, notOnPro, tc.everybody, tc.pro, tc.notOnPro)
			}
		})
	}
}

// seedPlans stores people on pro, on the free plan, without a plan and without a profile. Each of
// their ids visits on one day and buys on the next. With merges stopped, whoever changed keeps their
// older row, as they do on a server for a while.
func seedPlans(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID string) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if err := ch.Conn.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	inserted := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	exec("SYSTEM STOP MERGES profiles")
	for _, p := range []struct {
		id, externalID, properties string
		deleted                    uint8
	}{
		{"pro", "pro@example.com", `{"plan":"pro"}`, 0},
		{"free", "free@example.com", `{"plan":"free"}`, 0},
		{"none", "none@example.com", `{}`, 0},
		{"left", "left@example.com", `{"plan":"pro"}`, 0},
		{"left", "left@example.com", `{"plan":"free"}`, 0},
		{"joined", "joined@example.com", `{"plan":"free"}`, 0},
		{"joined", "joined@example.com", `{"plan":"pro"}`, 0},
		{"deleted", "deleted@example.com", `{"plan":"pro"}`, 0},
		{"deleted", "deleted@example.com", `{"plan":"pro"}`, 1},
		{"a-guest", "anon-a-guest", `{"plan":"free"}`, 0},
		{"z-guest", "anon-z-guest", `{"plan":"free"}`, 0},
		{"a-gone", "anon-a-gone", `{"plan":"free"}`, 0},
		{"a-gone", "anon-a-gone", `{"plan":"free"}`, 1},
	} {
		inserted = inserted.Add(time.Second)
		exec("INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, insert_time) VALUES (?, ?, ?, ?, ?, ?)",
			p.id, projectID, p.externalID, p.properties, p.deleted, inserted)
	}

	links := [][2]string{
		// Somebody on the free plan signed in first in the shared browser, and somebody on pro after them.
		{"anon-shared", "free"}, {"anon-shared", "pro"},
		// The app first identified these three by their anonymous ids, and then somebody on pro in the same
		// browser. Of two profiles that claim an id, the one with the smaller id has it: a-guest, but not
		// z-guest. Nor does a-gone, who is deleted.
		{"anon-a-guest", "pro"}, {"anon-z-guest", "pro"}, {"anon-a-gone", "pro"},
	}
	ids := []string{"anon-shared", "anon-visitor", "cookieless-visitor"}
	for _, guest := range []string{"a-guest", "z-guest", "a-gone"} {
		ids = append(ids, guest, "anon-"+guest)
	}
	for _, person := range []string{"pro", "free", "none", "left", "joined", "deleted"} {
		links = append(links, [2]string{"anon-" + person, person})
		ids = append(ids, person, person+"@example.com", "anon-"+person)
	}
	for _, link := range links {
		inserted = inserted.Add(time.Second)
		exec("INSERT INTO profile_aliases (alias_id, profile_id, project_id, insert_time) VALUES (?, ?, ?, ?)",
			link[0], link[1], projectID, inserted)
	}

	var events []testutil.Event
	for _, id := range ids {
		for day, kind := range []string{"visit", "purchase"} {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: id, Kind: kind,
				SessionID: uuid.NewString(), OccurTime: time.Date(2024, 1, 1+day, 12, 0, 0, 0, time.UTC),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
}
