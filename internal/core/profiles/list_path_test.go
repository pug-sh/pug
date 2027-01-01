package profiles_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// pathAfter asks what people did after an event of this kind on funnelDay.
func pathAfter(kind string) *insightsv1.QueryRequest {
	req := funnelOf()
	req.SetSpec(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
		UserFlow:    insightsv1.UserFlowQuery_builder{After: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build(),
	}.Build())
	return req
}

// TestProfilesList_Path pins who a list by path names: each person once, whatever ids they used on the way. Cookieless
// visitors, crawlers and deleted people are never listed, and the counts say how many of them the chart has there.
func TestProfilesList_Path(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-path"
	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{}`, funnelDay)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	seedDeletedProfile(ctx, t, ch, projectID, "p-gone", "gone@example.com", funnelDay)
	bot := map[string]string{"$bot": "true"}
	var events []testutil.Event
	did := func(projectID, distinctID string, auto map[string]string, kinds ...string) {
		for _, kind := range kinds {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
				Auto: auto, OccurTime: funnelDay.Add(time.Duration(len(events)) * time.Minute),
			})
		}
	}
	did(projectID, "anon-went-on", nil, "sign_up", "look_around", "purchase")
	did(projectID, "anon-stopped", nil, "sign_up", "look_around")
	did(projectID, "anon-left", nil, "sign_up")
	// One person: the second step under another id than the first.
	did(projectID, "anon-b", nil, "sign_up")
	did(projectID, "b@example.com", nil, "look_around")
	did(projectID, "gone@example.com", nil, "sign_up", "look_around")
	did(projectID, "cookieless-c", nil, "sign_up", "look_around")
	did(projectID, "crawler-x", bot, "sign_up", "look_around")
	did("proj-path-2", "anon-left", nil, "sign_up", "look_around")
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	req := pathAfter("sign_up")
	req.GetSpec().SetIncludeCookieless(true)
	req.GetSpec().SetIncludeBots(true)
	signUp := insights.PathNode{Role: insightsv1.UserFlowNode_ROLE_PICKED}
	lookAround, purchase := insights.PathNode{Depth: 1, Label: "look_around"}, insights.PathNode{Depth: 2, Label: "purchase"}
	service := eventLister(ch.Conn)
	for _, tc := range []struct {
		name   string
		at     insights.PathAt
		want   []string
		counts profiles.InsightCounts
	}{
		{"everybody who signed up", insights.PathAt{Node: signUp}, []string{"anon-left", "anon-stopped", "anon-went-on", "p-b"},
			profiles.InsightCounts{Count: 7, People: 7, Cookieless: 1, Crawlers: 1, Deleted: 1}},
		{"who looked around next", insights.PathAt{Node: lookAround}, []string{"anon-stopped", "anon-went-on", "p-b"},
			profiles.InsightCounts{Count: 6, People: 6, Cookieless: 1, Crawlers: 1, Deleted: 1}},
		{"and bought after that", insights.PathAt{Node: lookAround, Next: purchase}, []string{"anon-went-on"}, profiles.InsightCounts{Count: 1, People: 1}},
		{"and did nothing after that", insights.PathAt{Node: lookAround, Ended: true}, []string{"anon-stopped", "p-b"},
			profiles.InsightCounts{Count: 5, People: 5, Cookieless: 1, Crawlers: 1, Deleted: 1}},
		{"who did nothing at all", insights.PathAt{Node: signUp, Ended: true}, []string{"anon-left"}, profiles.InsightCounts{Count: 1, People: 1}},
		{"a step nobody took", insights.PathAt{Node: insights.PathNode{Depth: 1, Label: "refund"}}, nil, profiles.InsightCounts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			people, err := insights.NewExecutor(ch.Conn).PathPeople(projectID, req, tc.at, time.Now())
			if err != nil {
				t.Fatalf("PathPeople: %v", err)
			}
			var got []string
			for _, p := range walkPages(ctx, t, service, profiles.ListParams{ProjectID: projectID, Insight: people, PageSize: 2, IncludeBots: true}, 50) {
				got = append(got, p.ID)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
			if counts, err := service.CountInsight(ctx, projectID, people, true); err != nil || counts != tc.counts {
				t.Errorf("counts = %+v, %v, want %+v", counts, err, tc.counts)
			}
		})
	}
}

// The people of a chart are read inside the list's own query, and ClickHouse takes the settings from a query's outermost part
// alone. Without the chart's there, a list could take many times the memory of its chart.
func TestListInsight_RunsUnderTheSettingsOfItsChart(t *testing.T) {
	now := funnelDay.AddDate(0, 0, 2)
	for name, tc := range map[string]struct {
		chart  *insightsv1.QueryRequest
		people func(*insights.Executor, *insightsv1.QueryRequest) (*profiles.ListInsight, error)
	}{
		"funnel": {funnelOf("sign_up", "purchase"), func(e *insights.Executor, req *insightsv1.QueryRequest) (*profiles.ListInsight, error) {
			return e.FunnelPeople("acme", req, insights.FunnelAt{}, now)
		}},
		"path": {pathAfter("sign_up"), func(e *insights.Executor, req *insightsv1.QueryRequest) (*profiles.ListInsight, error) {
			return e.PathPeople("acme", req, insights.PathAt{}, now)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &recordingConn{}
			executor := insights.NewExecutor(conn)
			people, err := tc.people(executor, tc.chart)
			if err != nil {
				t.Fatal(err)
			}
			service := profiles.NewService(nil, conn).WithLimitedReader(conn)
			_, chart := insights.ExecuteQuery(t.Context(), executor, "acme", tc.chart, now)
			_, list := service.List(t.Context(), profiles.ListParams{ProjectID: "acme", PageSize: 50, Insight: people})
			_, counts := service.CountInsight(t.Context(), "acme", people, false)
			if len(conn.queries) != 3 {
				t.Fatalf("sent %d queries, want the chart's, the list's and that of its counts: %v", len(conn.queries), errors.Join(chart, list, counts))
			}
			want := settingsOf(conn.queries[0])
			delete(want, "use_query_cache")
			delete(want, "query_cache_ttl")
			if len(want) == 0 {
				t.Fatal("the chart's own query has no settings")
			}
			for i, what := range []string{"the list", "its counts"} {
				got := settingsOf(conn.queries[i+1])
				for setting, value := range want {
					if got[setting] != value {
						t.Errorf("%s: %s = %q, want the chart's %s", what, setting, got[setting], value)
					}
				}
			}
		})
	}
}

func settingsOf(sql string) map[string]string {
	settings := map[string]string{}
	if _, list, ok := strings.Cut(sql, "\nSETTINGS "); ok {
		for setting := range strings.SplitSeq(list, ", ") {
			name, value, _ := strings.Cut(setting, " = ")
			settings[name] = value
		}
	}
	return settings
}
