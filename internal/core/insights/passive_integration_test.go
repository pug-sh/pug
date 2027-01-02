package insights

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// sessionQuestions are questions about visits, one for each way that charts read them. None names an event that is passive. A usual
// range needs more visits than these tests have (TestIntegration_UsualRangeWithoutPassiveEvents).
func sessionQuestions() map[string]*insightsv1.InsightQuerySpec {
	typed := func(typ insightsv1.InsightType, spec insightsv1.InsightQuerySpec_builder) *insightsv1.InsightQuerySpec {
		spec.InsightType = typ.Enum()
		return spec.Build()
	}
	trends := insightsv1.InsightType_INSIGHT_TYPE_TRENDS
	asks := map[string]*insightsv1.InsightQuerySpec{}
	for _, metric := range []insightsv1.SessionMetric{
		insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION,
	} {
		asks[metric.String()] = typed(trends, insightsv1.InsightQuerySpec_builder{Session: insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build()})
	}
	for _, metric := range []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_ENTRY, insightsv1.SessionMetric_SESSION_METRIC_EXIT} {
		asks[metric.String()] = typed(trends, insightsv1.InsightQuerySpec_builder{
			Session:    insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
			Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$pathname")}.Build()},
		})
	}
	sessions := insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}
	asks["a number of sessions"] = typed(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, insightsv1.InsightQuerySpec_builder{Session: sessions.Build()})
	asks["a line with its usual range"] = typed(trends, insightsv1.InsightQuerySpec_builder{Session: sessions.Build(), IncludeUsualRange: proto.Bool(true)})
	asks["several numbers"] = typed(insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS, insightsv1.InsightQuerySpec_builder{Session: insightsv1.SessionQuery_builder{
		Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE},
	}.Build()})
	// A scope without a kind names no event, so a passive one that it fits isn't asked for either.
	sessions.Scope = commonv1.EventFilter_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
	}.Build()}}.Build()
	asks["events with a country"] = typed(trends, insightsv1.InsightQuerySpec_builder{Session: sessions.Build()})

	asks["what a visit began with"] = typed(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, insightsv1.InsightQuerySpec_builder{UserFlow: &insightsv1.UserFlowQuery{}})
	for source, page := range map[commonv1.PropertySource]string{
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY: "/home",
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT:  "/pets",
	} {
		// These count a purchase. Passive events only say which visits it's from.
		asks["purchases by "+source.String()] = typed(trends, insightsv1.InsightQuerySpec_builder{
			Events: eventQueries("buy"),
			FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(page), Source: source.Enum(),
			}.Build()}}.Build()},
		})
	}
	return asks
}

// Passive events are in no visit: they begin none, make none longer, don't count in one and aren't one. So a chart about
// visits has the answer that it has where they never came. A chart that names such an event has it as it was asked: then the
// answer is the one that it has where the same events are active. And a passive event of a bot makes the visit that it came in
// the bot's, as any other would: a chart leaves the visit out, or has it without that event when it's asked for bots too.
func TestIntegration_SessionsWithoutPassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	executor := NewExecutor(ch.Conn)

	const with, without, active = "with passive events", "without them", "where they are active"
	const bots, people = "where some are a bot's", "without the visits of bots"
	marked, unmarked, tagged := map[string]string{"$passive": "true"}, map[string]string{"$passive": "false"}, map[string]string{"$bot": "true"}
	var events []testutil.Event
	midnight := storedNow.Truncate(24 * time.Hour)
	for person := range 6 {
		for day := range 35 {
			if (person+day)%4 == 3 {
				continue
			}
			visit, night := uuid.NewString(), uuid.NewString()
			at := midnight.AddDate(0, 0, -day).Add(time.Duration(person)*80*time.Minute + 10*time.Minute)
			for _, e := range []struct {
				kind, path string
				mark       map[string]string
				session    string
				minute     int
				passive    bool
			}{
				{"page_view", "/preloaded", marked, visit, -4, true},
				{"page_view", "/home", nil, visit, 0, false},
				{"notification_received", "", nil, visit, 2, true},
				{"buy", "/home", nil, visit, 3, false},
				{"page_view", "/pets", nil, visit, 5, false},
				{"payment_failed", "", nil, visit, 20, true},
				{"page_view", "/closing", marked, visit, 24, true},
				{"notification_received", "", nil, night, 70, true},
			} {
				if day%3 == 1 && (e.minute == 3 || e.minute == 5) {
					continue // a visit of one page
				}
				event := testutil.Event{
					EventID: uuid.NewString(), DistinctID: fmt.Sprintf("person-%d", person), Kind: e.kind, SessionID: e.session,
					Auto:      map[string]string{"$country": []string{"IN", "US", "DE"}[person%3], "$pathname": e.path},
					OccurTime: at.Add(time.Duration(e.minute) * time.Minute),
				}
				if event.OccurTime.After(storedNow) {
					continue
				}
				add := func(project string, more map[string]string) {
					own := event
					own.ProjectID, own.Auto = project, maps.Clone(event.Auto)
					maps.Copy(own.Auto, more)
					events = append(events, own)
				}
				add(with, e.mark)
				ofABot := day%5 == 2 // so is each visit of these days, by its push alone
				switch {
				case !e.passive:
					add(active, nil)
					add(without, nil)
					add(bots, nil)
					if !ofABot {
						add(people, nil)
					}
				case ofABot && e.session == visit && e.kind == "notification_received":
					add(active, unmarked)
					add(bots, tagged)
				default:
					add(active, unmarked)
					add(bots, e.mark)
				}
			}
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	ask := func(t *testing.T, project string, spec *insightsv1.InsightQuerySpec) *insightsv1.QueryResponse {
		t.Helper()
		answer, err := ExecuteQuery(t.Context(), executor, project, askAt(storedNow, spec), storedNow)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	for name, spec := range sessionQuestions() {
		t.Run(name, func(t *testing.T) {
			want := ask(t, without, spec)
			if proto.Equal(want, ask(t, active, spec)) {
				t.Fatalf("the question has one answer with and without those events: %v", want)
			}
			if got := ask(t, with, spec); !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}

			if len(spec.GetEvents()) > 0 {
				return // it counts purchases, one by one, and none of them is a bot's
			}
			if proto.Equal(want, ask(t, people, spec)) {
				t.Fatalf("the question has one answer with and without those visits: %v", want)
			}
			if got, want := ask(t, bots, spec), ask(t, people, spec); !proto.Equal(got, want) {
				t.Errorf("without bots: got  %v\nwant %v", got, want)
			}
			spec = proto.CloneOf(spec)
			spec.SetIncludeBots(true)
			if got := ask(t, bots, spec); !proto.Equal(got, want) {
				t.Errorf("with bots: got  %v\nwant %v", got, want)
			}
		})
	}

	sessions, perSession := insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION
	for _, named := range []struct {
		kind   string
		metric insightsv1.SessionMetric
	}{{"notification_received", sessions}, {"notification_received", perSession}, {"page_view", perSession}} {
		t.Run(named.metric.String()+" of "+named.kind, func(t *testing.T) {
			spec := insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Session: insightsv1.SessionQuery_builder{
					Metric: named.metric.Enum(), Scope: commonv1.EventFilter_builder{Kind: proto.String(named.kind)}.Build(),
				}.Build(),
			}.Build()
			want := ask(t, active, spec)
			if proto.Equal(want, ask(t, without, spec)) {
				t.Fatalf("the question has one answer with and without those events: %v", want)
			}
			if got := ask(t, with, spec); !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}
