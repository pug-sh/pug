package dashboards

import (
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
)

// A server can meet a chart kind it doesn't know, for instance after going back to an older
// release. Every call about its dashboard still works, and about every other one.
func TestHandler_ATileItCantRead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, db := newIntegrationServerAndDB(t)
	ctx := authCtx(projectID)
	upsert := func(id, name string, tiles ...*dashboardsv1.DashboardTileInput) (*dashboardsv1.Dashboard, error) {
		req := dashboardsv1.DashboardsServiceUpsertRequest_builder{Id: proto.String(id), DisplayName: proto.String(name), Tiles: tiles}.Build()
		if err := protovalidate.Validate(req); err != nil {
			return nil, err
		}
		resp, err := s.Upsert(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return resp.Msg.GetDashboard(), nil
	}
	save := func(name string, tiles ...*dashboardsv1.DashboardTileInput) *dashboardsv1.Dashboard {
		t.Helper()
		created, err := s.Create(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceCreateRequest_builder{DisplayName: proto.String(name)}.Build()))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		saved, err := upsert(created.Msg.GetDashboard().GetId(), name, tiles...)
		if err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		return saved
	}

	place := dashboardsv1.GridPosition_builder{X: proto.Int32(36), Y: proto.Int32(4), W: proto.Int32(36), H: proto.Int32(22)}.Build()
	board := save("Board", dashboardsv1.DashboardTileInput_builder{
		DisplayName: proto.String("Signups"), Position: place, Insight: dashboardsv1.InsightTileContent_builder{Spec: validSpec()}.Build(),
	}.Build(), markdownTile("Note"))
	save("Another", markdownTile("Elsewhere"))
	chart, note := board.GetTiles()[0].GetId(), board.GetTiles()[1].GetId()
	if _, err := db.PgW.Exec(ctx, `update dashboard_tiles set insight_query = '{"insightType": "INSIGHT_TYPE_FROM_LATER"}' where id = $1`, chart); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		call func() (*dashboardsv1.Dashboard, error)
	}{
		{"List", func() (*dashboardsv1.Dashboard, error) {
			resp, err := s.List(ctx, connect.NewRequest(&dashboardsv1.DashboardsServiceListRequest{}))
			if err != nil {
				return nil, err
			}
			byID := map[string]*dashboardsv1.Dashboard{}
			for _, d := range resp.Msg.GetDashboards() {
				byID[d.GetId()] = d
			}
			if len(byID) != 2 {
				t.Errorf("listed %d dashboards, want both", len(byID))
			}
			return byID[board.GetId()], nil
		}},
		{"Get", func() (*dashboardsv1.Dashboard, error) {
			resp, err := s.Get(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceGetRequest_builder{Id: proto.String(board.GetId())}.Build()))
			if err != nil {
				return nil, err
			}
			return resp.Msg.GetDashboard(), nil
		}},
		{"Update", func() (*dashboardsv1.Dashboard, error) {
			resp, err := s.Update(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
				Id: proto.String(board.GetId()), DisplayName: proto.String("Renamed"),
			}.Build()))
			if err != nil {
				return nil, err
			}
			return resp.Msg.GetDashboard(), nil
		}},
		{"Upsert", func() (*dashboardsv1.Dashboard, error) {
			changed := markdownTile("Changed")
			changed.SetId(note)
			return upsert(board.GetId(), "Board", changed, dashboardsv1.DashboardTileInput_builder{
				Id: proto.String(chart), DisplayName: proto.String("Signups"), Position: place, Unreadable: &dashboardsv1.UnreadableTileContent{},
			}.Build())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.call()
			if err != nil {
				t.Fatal(err)
			}
			tiles := map[string]*dashboardsv1.DashboardTile{}
			for _, tile := range got.GetTiles() {
				tiles[tile.GetId()] = tile
			}
			if tile := tiles[chart]; !tile.HasUnreadable() || tile.GetDisplayName() != "Signups" || !proto.Equal(tile.GetPosition(), place) || !tiles[note].HasMarkdown() {
				t.Errorf("tiles = %v, want the chart as unreadable in its place, and the note", got.GetTiles())
			}
		})
	}

	t.Run("AddTiles", func(t *testing.T) {
		added, err := s.AddTiles(ctx, connect.NewRequest(addTilesRequest(board.GetId(), markdownTile("Added"))))
		if err != nil {
			t.Fatal(err)
		}
		if tiles := added.Msg.GetTiles(); len(tiles) != 1 || tiles[0].GetPosition().GetY() != 26 {
			t.Errorf("tiles = %v, want one below the chart", tiles)
		}
	})
	t.Run("QueryDashboard", func(t *testing.T) {
		resp, err := s.QueryDashboard(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{DashboardId: proto.String(board.GetId())}.Build()))
		if err != nil {
			t.Fatal(err)
		}
		if err := protovalidate.Validate(resp.Msg); err != nil {
			t.Errorf("the answer breaks its own rules: %v", err)
		}
		for _, tile := range resp.Msg.GetDashboard().GetTiles() {
			if tile.GetTile().GetId() == chart && (!tile.GetTile().HasUnreadable() || tile.GetErrorMessage() != "This chart can't be shown right now.") {
				t.Errorf("the chart = %v, want it unreadable with its message", tile)
			}
		}
	})

	var kind string
	if err := db.PgW.QueryRow(ctx, `select insight_query->>'insightType' from dashboard_tiles where id = $1`, chart).Scan(&kind); err != nil || kind != "INSIGHT_TYPE_FROM_LATER" {
		t.Errorf("the chart is stored as %q (%v), want its own kind", kind, err)
	}
}
