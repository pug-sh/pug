package insights

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

const dashboardBaseURL = "https://app.example.com/"

// answerTo is what a server whose dashboard is at baseURL answers to req, with no events in ClickHouse.
func answerTo(t *testing.T, baseURL string, auth rpc.AuthType, req *insightsv1.QueryRequest) *insightsv1.QueryResponse {
	t.Helper()
	executor := coreinsights.NewExecutor(insightstest.Empty{})
	s := NewServer(coreinsights.NewService(executor, insightstest.NoRedis()), executor, baseURL)
	resp, err := s.Query(authn.SetInfo(t.Context(), &rpc.Principal{
		AuthType: auth,
		Project:  &dbread.Project{ID: "proj_2f9k", ReportingTimezone: "Asia/Kolkata"},
	}), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	return resp.Msg
}

// The app's tests open these links, from the same file (src/pages/routegen/insights/open/link-cases.json).
// Change both.
func TestQuery_LinksItsChart(t *testing.T) {
	raw, err := os.ReadFile("testdata/link-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name     string          `json:"name"`
		Question json.RawMessage `json:"question"`
		Q        string          `json:"q"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	opened := map[insightsv1.InsightType]bool{}
	for _, c := range cases {
		req := &insightsv1.QueryRequest{}
		if err := protojson.Unmarshal(c.Question, req); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		opened[req.GetSpec().GetInsightType()] = true
		t.Run(c.Name, func(t *testing.T) {
			want := "https://app.example.com/p/proj_2f9k/insights/open#q=" + c.Q
			if got := answerTo(t, dashboardBaseURL, rpc.AuthTypeMCPToken, req).GetChartUrl(); got != want {
				t.Errorf("chart_url = %q, want %q", got, want)
			}
		})
	}
	for n, name := range insightsv1.InsightType_name {
		if insight := insightsv1.InsightType(n); drawn(insight) != opened[insight] {
			t.Errorf("%s: drawn = %t, and a case that the app opens = %t", name, drawn(insight), opened[insight])
		}
	}
}

func TestQuery_LeavesOutTheLink(t *testing.T) {
	const assistant = rpc.AuthTypeMCPToken
	for _, tt := range []struct {
		name    string
		baseURL string
		auth    rpc.AuthType
		insight insightsv1.InsightType
	}{
		{"for the dashboard's own call", dashboardBaseURL, rpc.AuthTypeJWT, insightsv1.InsightType_INSIGHT_TYPE_TRENDS},
		{"without the dashboard's address", "", assistant, insightsv1.InsightType_INSIGHT_TYPE_TRENDS},
		{"of a single number", dashboardBaseURL, assistant, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION},
		{"of session stats", dashboardBaseURL, assistant, insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS},
		{"of a usual range", dashboardBaseURL, assistant, insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := answerTo(t, tt.baseURL, tt.auth, lastDay(tt.insight, "signup"))
			if !resp.HasResult() {
				t.Fatal("no answer")
			}
			if resp.HasChartUrl() {
				t.Errorf("chart_url = %q, want none", resp.GetChartUrl())
			}
		})
	}
}

func TestQuery_LeavesOutTheLinkOfAUserFlowAtAnEvent(t *testing.T) {
	signup := commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
	for name, flow := range map[string]*insightsv1.UserFlowQuery{
		"after":  insightsv1.UserFlowQuery_builder{After: signup}.Build(),
		"before": insightsv1.UserFlowQuery_builder{Before: signup}.Build(),
	} {
		t.Run(name, func(t *testing.T) {
			req := lastDay(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, "")
			req.GetSpec().SetEvents(nil)
			req.GetSpec().SetUserFlow(flow)
			resp := answerTo(t, dashboardBaseURL, rpc.AuthTypeMCPToken, req)
			if !resp.GetUserFlow().HasTotal() {
				t.Fatal("no answer")
			}
			if resp.HasChartUrl() {
				t.Errorf("chart_url = %q, want none", resp.GetChartUrl())
			}
		})
	}
}

// A kind that isn't UTF-8 can't be packed. Connect lets none through, so it stands for whatever else goes wrong.
func TestQuery_AnswersWithoutALinkItCannotMake(t *testing.T) {
	resp := answerTo(t, dashboardBaseURL, rpc.AuthTypeMCPToken, lastDay(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, "\xff"))
	if !resp.HasTrends() || resp.HasChartUrl() {
		t.Errorf("has trends = %t, chart_url = %q, want an answer without a link", resp.HasTrends(), resp.GetChartUrl())
	}
}

// lastDay asks for kind by the hour, or for sessions where an insight takes no events.
func lastDay(insight insightsv1.InsightType, kind string) *insightsv1.QueryRequest {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insight.Enum()}
	if insight == insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS {
		spec.Session = insightsv1.SessionQuery_builder{
			Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS},
		}.Build()
	} else {
		spec.Events = []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()}
	}
	now := time.Now()
	return insightsv1.QueryRequest_builder{
		Spec:        spec.Build(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(now.AddDate(0, 0, -1)), To: timestamppb.New(now)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
	}.Build()
}
