package dashboards

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// Anyone with the link reads this answer, so it says that the chart can't be shown, not why.
func TestQuery_ATileItCantRead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	db := testutil.SetupPostgres(t)
	svc := coredashboards.NewService(db.PgRO, db.PgW)
	srv := &Server{service: svc} // no tile gets as far as a query, and the link has no password
	ctx := context.Background()
	orgID, projectID := xid.New().String(), xid.New().String()
	if _, err := db.PgW.Exec(ctx, `insert into orgs (id, display_name) values ($1, 'org')`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PgW.Exec(ctx, `insert into projects (id, org_id, display_name) values ($1, $2, 'proj')`, projectID, orgID); err != nil {
		t.Fatal(err)
	}
	_, token := seedSharedDashboard(t, ctx, svc, projectID, coredashboards.InsightTile{Spec: insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build()},
	}.Build()})
	if _, err := db.PgW.Exec(ctx, `update dashboard_tiles set insight_query = '{"insightType": "INSIGHT_TYPE_FROM_LATER"}'`); err != nil {
		t.Fatal(err)
	}

	resp, err := srv.Query(ctx, connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: proto.String(token)}.Build()))
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	tiles := resp.Msg.GetDashboard().GetTiles()
	if len(tiles) != 1 || !tiles[0].GetTile().HasUnreadable() || tiles[0].GetErrorMessage() != "This chart can't be shown right now." {
		t.Errorf("tiles = %v, want the chart as unreadable, with its message", tiles)
	}
}
