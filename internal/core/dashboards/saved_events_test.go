package dashboards

import (
	"maps"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// A tile keeps the saved event, and each draw counts what that stands for now. Neither the project's people nor those with
// a link get to see that in the tile. Only the project's people hear which one was deleted.
func TestRenderDashboard_SavedEvents(t *testing.T) {
	const signedUp, old = "d5l0a1b2c3d4e5f6g7h8", "d5l0a1b2c3d4e5f6g7h9"
	insights := coreinsights.NewService(coreinsights.NewExecutor(scalarConn{value: 42}), insightstest.NoRedis(),
		coreinsights.WithSavedEvents(insightstest.SavedEvents{
			{ID: signedUp, DisplayName: "Signed up", Events: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("secret_kind")}.Build()}},
			{ID: old, DisplayName: "Old one", DeleteTime: time.Now()},
		}))
	tile := func(id string) dbread.DashboardTile {
		query, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("@" + id)}.Build()}.Build()},
		}.Build())
		if err != nil {
			t.Fatal(err)
		}
		return dbread.DashboardTile{ID: id, Kind: int16(TileKindInsight), InsightQuery: query}
	}
	for signedIn, message := range map[bool]string{
		true:  `The saved event "Old one" was deleted. Pick another event in its place.`,
		false: cantBeShown,
	} {
		rendered, err := RenderDashboard(t.Context(), insights, DashboardWithTiles{Tiles: []dbread.DashboardTile{tile(signedUp), tile(old)}},
			DashboardQueryOverrides{SignedIn: signedIn})
		if err != nil {
			t.Fatal(err)
		}
		board := RenderedDashboardToRPC(t.Context(), rendered)
		if json, err := protojson.Marshal(board); err != nil || strings.Contains(string(json), "secret") {
			t.Errorf("signed in: %t: %v, and the board says what the saved event stands for: %s", signedIn, err, json)
		}
		drawn, gone := board.GetTiles()[0], board.GetTiles()[1]
		if total := drawn.GetResult().GetSegmentation().GetTotal(); total != 42 {
			t.Errorf("signed in: %t: the tile says %v (%s), want 42", signedIn, total, drawn.GetErrorMessage())
		}
		if got, want := drawn.GetResult().GetEventNames(), map[string]string{"@" + signedUp: "Signed up"}; !maps.Equal(got, want) {
			t.Errorf("signed in: %t: event names = %v, want %v", signedIn, got, want)
		}
		if kind := drawn.GetTile().GetInsight().GetSpec().GetEvents()[0].GetEvent().GetKind(); kind != "@"+signedUp {
			t.Errorf("signed in: %t: the tile's event is %q, want the saved one", signedIn, kind)
		}
		if gone.GetErrorReason() != commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED || gone.GetErrorMessage() != message {
			t.Errorf("signed in: %t: the tile of a deleted one = %s %q, want %q", signedIn, gone.GetErrorReason(), gone.GetErrorMessage(), message)
		}
	}
}
