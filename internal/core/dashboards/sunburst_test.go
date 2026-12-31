package dashboards

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// splitSpec is a trend of one event by properties. By two or more it can be a sunburst.
func splitSpec(kind string, properties ...string) *insightsv1.InsightQuerySpec {
	spec := trendsSpec(kind)
	for _, property := range properties {
		spec.SetBreakdowns(append(spec.GetBreakdowns(), insightsv1.Breakdown_builder{Property: proto.String(property)}.Build()))
	}
	return spec
}

// nestedSpec is splitSpec with nest_breakdowns.
func nestedSpec(kind string, properties ...string) *insightsv1.InsightQuerySpec {
	spec := splitSpec(kind, properties...)
	spec.SetNestBreakdowns(true)
	return spec
}

// sessionsSpec is a trend of metric by channel and campaign.
func sessionsSpec(metric insightsv1.SessionMetric, nested bool) *insightsv1.InsightQuerySpec {
	spec := splitSpec("", "$channel", "$utmCampaign")
	spec.SetEvents(nil)
	spec.SetSession(insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build())
	if nested {
		spec.SetNestBreakdowns(true)
	}
	return spec
}

const (
	howMany = insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	howLong = insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION
)

// storedTile is the row that saving p leaves.
func storedTile(t *testing.T, p TilePayload) dbread.DashboardTile {
	t.Helper()
	enc := mustEncode(t, p)
	return dbread.DashboardTile{
		ID: "stored", DisplayName: p.DisplayName, Description: p.Description, Kind: int16(enc.Kind), ViewMode: enc.ViewMode,
		InsightQuery: enc.InsightQuery, MarkdownBody: enc.MarkdownBody, Position: enc.Position, Compare: enc.Compare,
		Thresholds: enc.Thresholds, Header: enc.Header, Visualization: enc.Visualization, PayloadHash: enc.PayloadHash,
	}
}

// savedSpec is the spec as the tile's row has it.
func savedSpec(t *testing.T, enc EncodedTilePayload) *insightsv1.InsightQuerySpec {
	t.Helper()
	var spec insightsv1.InsightQuerySpec
	if err := MapToMessage(enc.InsightQuery, &spec); err != nil {
		t.Fatalf("MapToMessage: %v", err)
	}
	return &spec
}

// A sunburst without nest_breakdowns has nothing to draw, and neither has any other view with it. So every save leaves
// both or neither, whatever an old tab or a copied tile sends.
func TestTilePayload_SunburstAndNestBreakdownsGoTogether(t *testing.T) {
	split, nested := splitSpec("purchase", "$channel", "$utmCampaign"), nestedSpec("purchase", "$channel", "$utmCampaign")
	for _, tc := range []struct {
		name string
		view dashboardsv1.DashboardTileViewMode
		sent *insightsv1.InsightQuerySpec
		want *insightsv1.InsightQuerySpec
	}{
		{"a sunburst alone", viewRings, split, nested},
		{"both", viewRings, nested, nested},
		{"nest_breakdowns with another view", viewLine, nested, split},
		{"nest_breakdowns without a view", viewNone, nested, split},
		{"neither", viewLine, split, split},
		{"a sunburst of sessions", viewRings, sessionsSpec(howMany, false), sessionsSpec(howMany, true)},
		// The app says itself what these lack.
		{"a sunburst of one breakdown", viewRings, splitSpec("purchase", "$channel"), splitSpec("purchase", "$channel")},
		{"a sunburst of a top K", viewRings, topKSpec(), topKSpec()},
		{"a sunburst of how long sessions are", viewRings, sessionsSpec(howLong, false), sessionsSpec(howLong, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := proto.CloneOf(tc.sent)
			enc := mustEncode(t, TilePayload{DisplayName: "Rings", Content: InsightTile{Spec: sent}, ViewMode: tc.view})
			if got := savedSpec(t, enc); !proto.Equal(got, tc.want) {
				t.Errorf("saved %v, want %v", got, tc.want)
			}
			if want := normalizedTileViewModeProto(TileKindInsight, tc.view).String(); enc.ViewMode != want {
				t.Errorf("saved as %s, want %s", enc.ViewMode, want)
			}
			if !proto.Equal(sent, tc.sent) {
				t.Errorf("the save changed the spec it was given: %v", sent)
			}
			// The client goes on with what it sent, or with what Get returns. Saving either again writes nothing.
			again := mustEncode(t, TilePayload{DisplayName: "Rings", Content: InsightTile{Spec: savedSpec(t, enc)}, ViewMode: tc.view})
			if !bytes.Equal(again.PayloadHash, enc.PayloadHash) {
				t.Error("saving what was saved gives another hash")
			}
		})
	}
}

func TestUpsertAndAddTiles_SaveASunburstWithNestBreakdowns(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	want := nestedSpec("purchase", "$channel", "$utmCampaign")
	rings := func(name string) TilePayload {
		return TilePayload{DisplayName: name, Content: InsightTile{Spec: splitSpec("purchase", "$channel", "$utmCampaign")}, ViewMode: viewRings}
	}
	seeded := seedBoard(t, svc, projectID, UpsertTileInput{Payload: rings("Saved")})
	if _, err := svc.AddTiles(t.Context(), projectID, seeded.Dashboard.ID, []TilePayload{rings("Added")}); err != nil {
		t.Fatalf("AddTiles: %v", err)
	}

	_, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
	if len(tiles) != 2 {
		t.Fatalf("got %d tiles, want 2", len(tiles))
	}
	for _, row := range tiles {
		if msg := tileMessage(t, row); msg.GetViewMode() != viewRings || !proto.Equal(msg.GetInsight().GetSpec(), want) {
			t.Errorf("%s: %v with %v, want a sunburst with %v", row.DisplayName, msg.GetViewMode(), msg.GetInsight().GetSpec(), want)
		}
	}
}

// patchCase is what a call makes of one tile.
type patchCase struct {
	name    string
	stored  *TilePayload // nil for a new tile
	call    PatchTileInput
	view    dashboardsv1.DashboardTileViewMode
	spec    *insightsv1.InsightQuerySpec
	refused string // what the message says after the tile's name
}

func (tc patchCase) check(t *testing.T) {
	var stored []dbread.DashboardTile
	label := "tiles[0]"
	if tc.stored != nil {
		stored, tc.call.ID, label = []dbread.DashboardTile{storedTile(t, *tc.stored)}, "stored", "tile stored"
	}
	tiles, _, err := mergeTiles(t.Context(), stored, PatchDashboardInput{Tiles: []PatchTileInput{tc.call}})
	if tc.refused != "" {
		refusal, ok := errors.AsType[*InvalidTileError](err)
		if !ok || !strings.HasPrefix(refusal.Message, label+tc.refused) {
			t.Errorf("err = %v, want it refused with %q", err, label+tc.refused)
		}
		return
	}
	if err != nil {
		t.Fatalf("mergeTiles: %v", err)
	}
	enc, err := tiles[0].encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if got := savedSpec(t, enc); enc.ViewMode != tc.view.String() || !proto.Equal(got, tc.spec) {
		t.Errorf("saved %s with %v, want %s with %v", enc.ViewMode, got, tc.view, tc.spec)
	}
}

// An assistant can name the chart, the flag or both.
func TestPatch_Sunburst(t *testing.T) {
	split, nested := splitSpec("purchase", "$channel", "$utmCampaign"), nestedSpec("purchase", "$channel", "$utmCampaign")
	other, otherNested := splitSpec("signup", "$country", "$city"), nestedSpec("signup", "$country", "$city")
	one := splitSpec("purchase", "$channel")
	rings := &TilePayload{DisplayName: "Rings", Content: InsightTile{Spec: nested}, ViewMode: viewRings}
	lines := &TilePayload{DisplayName: "Lines", Content: InsightTile{Spec: split}, ViewMode: viewArea}
	ranked := &TilePayload{DisplayName: "Ranked", Content: InsightTile{Spec: topKSpec()}, ViewMode: viewTable}
	// What only the app can save: a sunburst of a spec that can't be one.
	stuck := &TilePayload{DisplayName: "Stuck", Content: InsightTile{Spec: one}, ViewMode: viewRings}

	const notRings, notAlone = " can't be a sunburst: ", " has nest_breakdowns, which goes with CHART_SUNBURST alone"
	for _, tc := range []patchCase{
		{"new, the chart", nil, PatchTileInput{Spec: split, ViewMode: viewRings}, viewRings, nested, ""},
		{"new, the flag", nil, PatchTileInput{Spec: nested}, viewRings, nested, ""},
		{"new, both", nil, PatchTileInput{Spec: nested, ViewMode: viewRings}, viewRings, nested, ""},
		{"new, neither", nil, PatchTileInput{Spec: split}, viewLine, split, ""},
		{"new, sessions", nil, PatchTileInput{Spec: sessionsSpec(howMany, false), ViewMode: viewRings}, viewRings, sessionsSpec(howMany, true), ""},
		{"new, the flag with another chart", nil, PatchTileInput{Spec: nested, ViewMode: viewLine}, 0, nil, notAlone},
		{"new, one breakdown", nil, PatchTileInput{Spec: one, ViewMode: viewRings}, 0, nil, notRings},
		{"new, a top K", nil, PatchTileInput{Spec: topKSpec(), ViewMode: viewRings}, 0, nil, notRings},
		{"new, how long sessions are", nil, PatchTileInput{Spec: sessionsSpec(howLong, false), ViewMode: viewRings}, 0, nil, notRings},

		{"lines, the chart", lines, PatchTileInput{ViewMode: viewRings}, viewRings, nested, ""},
		{"lines, the flag", lines, PatchTileInput{Spec: otherNested}, viewRings, otherNested, ""},
		{"lines, another spec", lines, PatchTileInput{Spec: other}, viewArea, other, ""},
		{"lines, the flag with another chart", lines, PatchTileInput{Spec: otherNested, ViewMode: viewTable}, 0, nil, notAlone},
		{"a top K, the chart", ranked, PatchTileInput{ViewMode: viewRings}, 0, nil, notRings},
		{"a top K, a trend with the flag", ranked, PatchTileInput{Spec: nested}, viewRings, nested, ""},

		{"a sunburst, another chart", rings, PatchTileInput{ViewMode: viewTable}, viewTable, split, ""},
		{"a sunburst, another spec", rings, PatchTileInput{Spec: other}, viewRings, otherNested, ""},
		{"a sunburst, another spec and chart", rings, PatchTileInput{Spec: other, ViewMode: viewArea}, viewArea, other, ""},
		{"a sunburst, a spec that can't be one", rings, PatchTileInput{Spec: one}, 0, nil, notRings},
		{"a sunburst, that spec and its chart", rings, PatchTileInput{Spec: one, ViewMode: viewLine}, viewLine, one, ""},
		{"a sunburst, a top K", rings, PatchTileInput{Spec: topKSpec()}, viewTable, topKSpec(), ""},
		{"a sunburst, its name", rings, PatchTileInput{DisplayName: proto.String("Renamed")}, viewRings, nested, ""},
		{"a sunburst that can't be one, its name", stuck, PatchTileInput{DisplayName: proto.String("Renamed")}, viewRings, one, ""},
	} {
		t.Run(tc.name, tc.check)
	}
}

// A view this server doesn't know may need nest_breakdowns too. It reads that tile as a line chart, so an assistant's
// new name for it must not take the flag away.
func TestPatch_KeepsNestBreakdownsForAViewItDoesntKnow(t *testing.T) {
	row := storedTile(t, TilePayload{DisplayName: "Later", Content: InsightTile{Spec: nestedSpec("purchase", "$channel", "$utmCampaign")}, ViewMode: viewRings})
	row.ViewMode = "DASHBOARD_TILE_VIEW_MODE_FROM_LATER"

	tiles, _, err := mergeTiles(t.Context(), []dbread.DashboardTile{row},
		PatchDashboardInput{Tiles: []PatchTileInput{{ID: row.ID, DisplayName: proto.String("Renamed")}}})
	if err != nil {
		t.Fatalf("mergeTiles: %v", err)
	}
	enc, err := tiles[0].encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if enc.ViewMode != row.ViewMode || !reflect.DeepEqual(enc.InsightQuery, row.InsightQuery) {
		t.Errorf("saved %s with %v, want %s with %v", enc.ViewMode, enc.InsightQuery, row.ViewMode, row.InsightQuery)
	}
}
