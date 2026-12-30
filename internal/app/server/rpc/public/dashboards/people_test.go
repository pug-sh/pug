package dashboards

import (
	"context"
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

// The public answer has a chart that lists people only by name and place. Signed in, the same dashboard has
// every string looked for here.
func TestQuery_LeavesOutAChartThatListsPeople(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, svc, projectID, ch := newPublicIntegrationServerInZone(t, "")
	ctx := context.Background()
	var events []testutil.Event
	for _, person := range []string{"person-1", "person-2"} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: person, Kind: "page_view", SessionID: uuid.NewString(),
			Auto: map[string]string{"$pathname": "/pricing", "$country": "NO"}, OccurTime: time.Now().Add(-time.Hour),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	if err := ch.Conn.Exec(ctx, "INSERT INTO profiles (project_id, id, external_id, properties) VALUES (?, ?, ?, ?)",
		projectID, "person-1", "external-1", `{"plan": "team", "city": "Oslo"}`); err != nil {
		t.Fatal(err)
	}

	pageViews := commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()
	ranking := func(topK *insightsv1.TopKQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: topK}.Build()
	}
	people := ranking(insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(), Scope: pageViews}.Build())
	people.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS.Enum(),
		Value: proto.String("trial"), Source: commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()}}.Build()})
	var tiles []coredashboards.UpsertTileInput
	for i, chart := range []struct {
		name string
		spec *insightsv1.InsightQuerySpec
	}{
		{"Top people", people},
		{"Top pages", ranking(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(), Property: proto.String("$pathname"), Scope: pageViews,
		}.Build())},
		{"Top events", ranking(insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum()}.Build())},
		{"Countries", insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(), Map: &insightsv1.MapQuery{}}.Build()},
	} {
		tiles = append(tiles, coredashboards.UpsertTileInput{Payload: coredashboards.TilePayload{
			DisplayName: chart.name, Content: coredashboards.InsightTile{Spec: chart.spec},
			Position: dashboardsv1.GridPosition_builder{X: proto.Int32(0), Y: proto.Int32(int32(i) * 40), W: proto.Int32(36), H: proto.Int32(40)}.Build(),
		}})
	}
	dashboardID, token := seedSharedMarkdownDashboard(t, ctx, svc, projectID)
	if _, err := svc.UpsertDashboard(ctx, projectID, dashboardID, coredashboards.UpsertDashboardInput{DisplayName: "Shared", Tiles: tiles}); err != nil {
		t.Fatalf("UpsertDashboard: %v", err)
	}

	shared, err := srv.Query(ctx, connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: proto.String(token)}.Build()))
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	signedIn, err := dashboardrpc.NewServer(svc, srv.insights).QueryDashboard(
		authn.SetInfo(ctx, &rpc.Principal{Project: &dbread.Project{ID: projectID}}),
		connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{DashboardId: proto.String(dashboardID)}.Build()))
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}

	sharedJSON, signedInJSON := protojson.Format(shared.Msg), protojson.Format(signedIn.Msg)
	for _, s := range []string{"person-1", "external-1", "plan", "team", "city", "Oslo", "person-2", "trial"} {
		if strings.Contains(sharedJSON, s) {
			t.Errorf("the public answer has %q", s)
		}
		if !strings.Contains(signedInJSON, s) {
			t.Errorf("the signed-in answer has no %q", s)
		}
	}

	got, whole := shared.Msg.GetDashboard().GetTiles(), signedIn.Msg.GetDashboard().GetTiles()
	if len(got) != len(tiles) || len(whole) != len(tiles) {
		t.Fatalf("%d public and %d signed-in tiles, want %d of each", len(got), len(whole), len(tiles))
	}
	if left := got[0]; left.GetTile().GetDisplayName() != "Top people" || !proto.Equal(left.GetTile().GetPosition(), whole[0].GetTile().GetPosition()) ||
		left.GetErrorMessage() != "This chart lists people, so it isn't shown here." {
		t.Errorf("the chart of people = %v, want its name, its place and the sentence", left)
	}
	for i := 1; i < len(tiles); i++ {
		if !proto.Equal(got[i].GetTile(), whole[i].GetTile()) {
			t.Errorf("public tile  %v\nsigned-in one %v", got[i].GetTile(), whole[i].GetTile())
		}
		rows := got[i].GetResult().GetTopK()
		if len(rows.GetRows()) == 0 || !proto.Equal(rows, whole[i].GetResult().GetTopK()) {
			t.Errorf("%s: public rows %v (%s), signed-in rows %v", got[i].GetTile().GetDisplayName(), rows, got[i].GetErrorMessage(), whole[i].GetResult().GetTopK())
		}
	}
}
