package dashboards

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	dashboardrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/dashboards"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// The query runs with what its filter looks for and with its hidden lines, and the public answer says neither. Signed
// in, the same dashboard has both.
func TestQuery_LeavesOutWhatThePageDoesntDraw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, svc, projectID, ch := newPublicIntegrationServerInZone(t, "")
	ctx := t.Context()
	var events []testutil.Event
	for kind, plans := range map[string][]string{"signup": {"team", "team", "team", "free"}, "visit": {"free", "team"}, "refund": {"team"}} {
		for _, plan := range plans {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: uuid.NewString(), Kind: kind, SessionID: uuid.NewString(),
				Custom: map[string]string{"plan": plan}, OccurTime: time.Now().Add(-time.Hour),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	event := func(kind string, hidden bool, filters ...*commonv1.PropertyFilter) *insightsv1.EventQuery {
		return insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: &kind, Filters: filters}.Build(), Hidden: &hidden,
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()
	}
	dashboardID, token := seedSharedDashboard(t, ctx, svc, projectID, coredashboards.InsightTile{Spec: insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{
			event("signup", false, commonv1.PropertyFilter_builder{
				Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("team"),
			}.Build()),
			event("refund", true),
			event("visit", true),
		},
		Formulas: []*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A / C")}.Build()},
	}.Build()})

	shared, err := srv.Query(ctx, connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: &token}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	signedIn, err := dashboardrpc.NewServer(svc, srv.insights).QueryDashboard(
		authn.SetInfo(ctx, &rpc.Principal{Project: &dbread.Project{ID: projectID}}),
		connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{DashboardId: &dashboardID}.Build()))
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{"team", "refund"} {
		if json := protojson.Format(shared.Msg); strings.Contains(json, s) {
			t.Errorf("the public answer has %q: %s", s, json)
		}
		if json := protojson.Format(signedIn.Msg); !strings.Contains(json, s) {
			t.Errorf("the signed-in answer has no %q: %s", s, json)
		}
	}
	totals := func(dashboard *dashboardsv1.RenderedDashboard) map[int32]float64 {
		totals := map[int32]float64{}
		for _, series := range dashboard.GetTiles()[0].GetResult().GetTrends().GetSeries() {
			for _, point := range series.GetPoints() {
				totals[series.GetEventIndex()] += point.GetValue()
			}
		}
		return totals
	}
	if got := totals(signedIn.Msg.GetDashboard()); len(got) != 3 || got[0] != 3 || got[1] != 1 || got[2] != 2 {
		t.Errorf("signed in: %v, want 3 signups, 1 refund and 2 visits", got)
	}
	if got := totals(shared.Msg.GetDashboard()); len(got) != 2 || got[0] != 3 || got[2] != 2 {
		t.Errorf("by the link: %v, want 3 signups and 2 visits in their places", got)
	}
}
