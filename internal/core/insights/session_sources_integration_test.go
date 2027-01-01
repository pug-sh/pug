package insights

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// askedBySession are everyInsight's questions, and one of each other way that events are read for a chart.
func askedBySession() map[string]*insightsv1.InsightQuerySpec {
	typed := func(typ insightsv1.InsightType, spec insightsv1.InsightQuerySpec_builder) *insightsv1.InsightQuerySpec {
		spec.InsightType = typ.Enum()
		return spec.Build()
	}
	trends, segmentation := insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION
	kind := func(name string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(name)}.Build()
	}
	byCountry := []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()}
	people := eventQueries("view")
	people[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
	median := eventQueries("buy")
	median[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE)
	median[0].SetAggregationProperty("amount")
	median[0].SetPercentile(50)

	asks := everyInsight()
	delete(asks, "return on ad spend") // no filter applies to what was spent, and lifetime value asks for the rest in the same way
	asks["trends of one event"] = typed(trends, insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")})
	asks["trends of two events"] = typed(trends, insightsv1.InsightQuerySpec_builder{Events: eventQueries("view", "buy")})
	asks["trends of each kind beside one"] = typed(trends, insightsv1.InsightQuerySpec_builder{Events: eventQueries("view", "")})
	asks["trends of people by country"] = typed(trends, insightsv1.InsightQuerySpec_builder{Events: people, Breakdowns: byCountry})
	asks["a median"] = typed(segmentation, insightsv1.InsightQuerySpec_builder{Events: median})
	asks["top countries"] = typed(insightsv1.InsightType_INSIGHT_TYPE_TOP_K, insightsv1.InsightQuerySpec_builder{
		TopK: insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(), Property: proto.String("$country")}.Build(),
	})
	for name, flow := range map[string]insightsv1.UserFlowQuery_builder{
		"a flow after an event": {After: kind("view")}, "a flow before an event": {Before: kind("buy")}, "a flow between two": {After: kind("view"), Before: kind("buy")},
	} {
		asks[name] = typed(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, insightsv1.InsightQuerySpec_builder{UserFlow: flow.Build()})
	}
	viewed := commonv1.EventFilter_builder{
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
		}.Build()},
	}.Build()
	for name, scope := range map[string]*commonv1.EventFilter{
		"sessions": nil, "sessions by their pages": kind("page_view"), "sessions by what they bought": kind("buy"), "sessions by some events": viewed,
	} {
		asks[name] = typed(trends, insightsv1.InsightQuerySpec_builder{
			Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION.Enum(), Scope: scope}.Build(),
		})
	}
	asks["a number of sessions"] = typed(segmentation, insightsv1.InsightQuerySpec_builder{
		Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
	})
	asks["a usual range of sessions"] = typed(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE, insightsv1.InsightQuerySpec_builder{
		Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
	})
	return asks
}

// Of a filter by where sessions began or ended, a chart has all that those sessions did and nothing else. So its answer is
// the one that the same question without that filter has where no other sessions are, for each way that charts read events.
//
// Sessions that don't begin or end on the chosen page see it in between, so that neither an event's own page nor one page
// anywhere in a session will do. Some begin the evening before a day, and some end after it.
func TestIntegration_EveryInsightBySession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	executor := NewExecutor(ch.Conn)

	const everybody = "everybody"
	chosen := map[commonv1.PropertySource]string{
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY: "/ad",
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT:  "/bye",
	}
	var events []testutil.Event
	midnight := storedNow.Truncate(24 * time.Hour)
	for person := range 12 {
		began, early := "/ad", "/other"
		if person%2 == 1 {
			began, early = "/home", "/ad"
		}
		ended, late := "/bye", "/other"
		if person/2%2 == 1 {
			ended, late = "/faq", "/bye"
		}
		country := []string{"IN", "US", "DE"}[person%3]
		type step struct{ kind, path string }
		steps := slices.Concat(
			[]step{{"view", "/other"}, {"page_view", began}, {"view", "/other"}, {"page_view", early}, {"buy", "/other"}},
			slices.Repeat([]step{{"view", "/other"}, {"page_view", "/other"}, {"buy", "/other"}}, person%5),
			[]step{{"page_view", late}, {"page_view", ended}, {"view", "/other"}},
		)
		// They come every day, every other or every third, and have done so for weeks, or since a day of either range.
		every, since := 1+person%3, []int{52, 20, 9}[person/4]
		for visit := range since/every + 1 {
			session := uuid.NewString()
			at := midnight.AddDate(0, 0, -visit*every).Add(time.Duration(person)*2*time.Hour - 15*time.Minute)
			for i, e := range steps {
				event := testutil.Event{
					EventID: uuid.NewString(), DistinctID: fmt.Sprintf("person-%d", person), Kind: e.kind, SessionID: session,
					Auto:      map[string]string{"$country": country, "$pathname": e.path},
					Custom:    map[string]string{"amount": strconv.Itoa(5 + person%4*30 + visit)},
					OccurTime: at.Add(time.Duration(i*(1+visit%14)) * 3 * time.Minute),
				}
				projects := []string{everybody}
				if began == chosen[commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY] {
					projects = append(projects, commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY.String())
				}
				if ended == chosen[commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT] {
					projects = append(projects, commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT.String())
				}
				for _, project := range projects {
					event.ProjectID = project
					events = append(events, event)
				}
			}
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	ask := func(t *testing.T, project string, spec *insightsv1.InsightQuerySpec, from, to time.Time) *insightsv1.QueryResponse {
		t.Helper()
		req := askAt(storedNow, spec)
		req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build())
		answer, err := ExecuteQuery(t.Context(), executor, project, req, storedNow)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	filteredBy := func(spec *insightsv1.InsightQuerySpec, filter commonv1.PropertyFilter_builder) *insightsv1.InsightQuerySpec {
		own := proto.CloneOf(spec)
		own.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{filter.Build()}}.Build()})
		return own
	}
	for source, path := range chosen {
		for name, spec := range askedBySession() {
			// Every event has a country. With this filter the rollups, which order a chart's series in their own way, leave the
			// question to events as well.
			spec = filteredBy(spec, commonv1.PropertyFilter_builder{
				Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
			})
			bySession := filteredBy(spec, commonv1.PropertyFilter_builder{
				Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(path),
				Source: source.Enum(),
			})
			ranges := map[string][2]time.Time{
				"until now": {midnight.AddDate(0, 0, -12), storedNow},
				// What people do after it counts in a funnel, and in what they are worth.
				"earlier": {midnight.AddDate(0, 0, -25), midnight.AddDate(0, 0, -18)},
			}
			if spec.GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE {
				ranges = map[string][2]time.Time{"today": {midnight, storedNow}, "a day": {midnight.AddDate(0, 0, -3), midnight.AddDate(0, 0, -2)}}
			}
			for dates, r := range ranges {
				t.Run(source.String()+"/"+name+"/"+dates, func(t *testing.T) {
					want := ask(t, source.String(), spec, r[0], r[1])
					if proto.Equal(want, ask(t, everybody, spec, r[0], r[1])) {
						t.Fatalf("the question has one answer with and without the other sessions: %v", want)
					}
					if got := ask(t, everybody, bySession, r[0], r[1]); !proto.Equal(got, want) {
						t.Errorf("got  %v\nwant %v", got, want)
					}
				})
			}
		}
	}
}
