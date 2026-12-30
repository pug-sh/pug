package dashboards

import (
	"context"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func addTilesRequest(dashboardID string, tiles ...*dashboardsv1.DashboardTileInput) *dashboardsv1.DashboardsServiceAddTilesRequest {
	return dashboardsv1.DashboardsServiceAddTilesRequest_builder{DashboardId: proto.String(dashboardID), Tiles: tiles}.Build()
}

func markdownTile(name string) *dashboardsv1.DashboardTileInput {
	return dashboardsv1.DashboardTileInput_builder{
		DisplayName: proto.String(name),
		Markdown:    dashboardsv1.MarkdownTileContent_builder{Body: proto.String(name)}.Build(),
	}.Build()
}

func TestHandler_AddTiles_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.AddTiles(context.Background(), connect.NewRequest(addTilesRequest("dash", markdownTile("a"))))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_AddTiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, svc := newIntegrationServer(t)
	dash, err := svc.CreateDashboard(context.Background(), projectID, "Board", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	add := func(dashboardID string, tiles ...*dashboardsv1.DashboardTileInput) ([]*dashboardsv1.DashboardTile, error) {
		resp, err := s.AddTiles(authCtx(projectID), connect.NewRequest(addTilesRequest(dashboardID, tiles...)))
		if err != nil {
			return nil, err
		}
		return resp.Msg.GetTiles(), nil
	}

	tiles, err := add(dash.ID, markdownTile("First"), markdownTile("Second"))
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}
	if len(tiles) != 2 || tiles[0].GetDisplayName() != "First" || tiles[1].GetDisplayName() != "Second" ||
		tiles[0].GetId() == "" || tiles[0].GetDashboardId() != dash.ID {
		t.Errorf("tiles = %v, want the two sent, in order, with ids", tiles)
	}

	_, err = add("missing", markdownTile("a"))
	assertCode(t, err, connect.CodeNotFound)
	assertReason(t, err, apperr.ReasonDashboardNotFound)

	for _, tooLarge := range []*dashboardsv1.DashboardTileInput{
		sizedTile(insightstest.OverMaxSize(), viewLine),
		sizedTile(insightstest.OfSize(coreinsights.MaxSpecBytes), viewSunburst),
	} {
		_, err = add(dash.ID, markdownTile("a"), tooLarge)
		assertCode(t, err, connect.CodeInvalidArgument)
		assertReason(t, err, apperr.ReasonInvalidInsightQuery)
		if err == nil || !strings.Contains(err.Error(), "tiles[1]: the query is larger than 256 KiB") {
			t.Errorf("a %v: err = %v, want it to name tiles[1] and the limit", tooLarge.GetViewMode(), err)
		}
	}

	badFormula := validSpec()
	badFormula.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
	badFormula.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("Z / A")}.Build()})
	_, err = add(dash.ID, dashboardsv1.DashboardTileInput_builder{
		Insight: dashboardsv1.InsightTileContent_builder{Spec: badFormula}.Build(),
	}.Build())
	assertCode(t, err, connect.CodeInvalidArgument)
	assertReason(t, err, apperr.ReasonInvalidInsightQuery)

	rest := make([]*dashboardsv1.DashboardTileInput, coredashboards.MaxDashboardTiles-1)
	for i := range rest {
		rest[i] = markdownTile("")
		rest[i].GetMarkdown().SetBody("note")
	}
	_, err = add(dash.ID, rest...)
	assertCode(t, err, connect.CodeInvalidArgument)
	assertReason(t, err, apperr.ReasonDashboardTileLimit)
	if _, err = add(dash.ID, rest[:coredashboards.MaxDashboardTiles-2]...); err != nil {
		t.Errorf("filling the dashboard to the limit: %v", err)
	}
}

func TestAddTilesRequest_Validation(t *testing.T) {
	withID := markdownTile("a")
	withID.SetId("tile")
	many := make([]*dashboardsv1.DashboardTileInput, 101)
	for i := range many {
		many[i] = markdownTile("a")
	}
	for name, tc := range map[string]struct {
		req   *dashboardsv1.DashboardsServiceAddTilesRequest
		valid bool
	}{
		"one tile":           {addTilesRequest("dash", markdownTile("a")), true},
		"an empty id":        {addTilesRequest("dash", dashboardsv1.DashboardTileInput_builder{Id: proto.String(""), Markdown: withID.GetMarkdown()}.Build()), true},
		"no dashboard":       {dashboardsv1.DashboardsServiceAddTilesRequest_builder{Tiles: many[:1]}.Build(), false},
		"no tiles":           {addTilesRequest("dash"), false},
		"too many tiles":     {addTilesRequest("dash", many...), false},
		"a tile's own id":    {addTilesRequest("dash", withID), false},
		"a tile's content":   {addTilesRequest("dash", &dashboardsv1.DashboardTileInput{}), false},
		"an unreadable tile": {addTilesRequest("dash", dashboardsv1.DashboardTileInput_builder{Unreadable: &dashboardsv1.UnreadableTileContent{}}.Build()), false},
	} {
		if err := protovalidate.Validate(tc.req); (err == nil) != tc.valid {
			t.Errorf("%s: err = %v, want valid %v", name, err, tc.valid)
		}
	}
}
