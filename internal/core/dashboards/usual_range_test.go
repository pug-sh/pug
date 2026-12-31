package dashboards

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"

	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// rangedSpec is trendsSpec with its usual range.
func rangedSpec(kind string) *insightsv1.InsightQuerySpec {
	spec := trendsSpec(kind)
	spec.SetIncludeUsualRange(true)
	return spec
}

// Only a line and an area chart draw a usual range, and working one out takes a query of its own. So no other view is
// saved with one, whatever an old tab or a copied tile sends.
func TestTilePayload_OnlyLinesKeepAUsualRange(t *testing.T) {
	for number, name := range dashboardsv1.DashboardTileViewMode_name {
		view := dashboardsv1.DashboardTileViewMode(number)
		want := trendsSpec("purchase")
		if view == viewLine || view == viewArea || view == viewNone { // none is saved as a line
			want = rangedSpec("purchase")
		}
		sent := rangedSpec("purchase")
		enc := mustEncode(t, TilePayload{DisplayName: "Purchases", Content: InsightTile{Spec: sent}, ViewMode: view})
		if got := savedSpec(t, enc); !proto.Equal(got, want) {
			t.Errorf("%s: saved %v, want %v", name, got, want)
		}
		if !proto.Equal(sent, rangedSpec("purchase")) {
			t.Errorf("%s: the save changed the spec it was given: %v", name, sent)
		}
		again := mustEncode(t, TilePayload{DisplayName: "Purchases", Content: InsightTile{Spec: want}, ViewMode: view})
		if !bytes.Equal(again.PayloadHash, enc.PayloadHash) {
			t.Errorf("%s: saving what was saved gives another hash", name)
		}
	}
}

func TestPatch_UsualRange(t *testing.T) {
	plain, ranged, other := trendsSpec("purchase"), rangedSpec("purchase"), rangedSpec("signup")
	area := &TilePayload{DisplayName: "Area", Content: InsightTile{Spec: ranged}, ViewMode: viewArea}
	table := &TilePayload{DisplayName: "Table", Content: InsightTile{Spec: plain}, ViewMode: viewTable}
	ranked := &TilePayload{DisplayName: "Ranked", Content: InsightTile{Spec: topKSpec()}, ViewMode: viewTable}

	const notALine = " has include_usual_range, which goes with CHART_LINE or CHART_AREA alone"
	for _, tc := range []patchCase{
		{"new", nil, PatchTileInput{Spec: ranged}, viewLine, ranged, ""},
		{"new, an area", nil, PatchTileInput{Spec: ranged, ViewMode: viewArea}, viewArea, ranged, ""},
		{"new, a table", nil, PatchTileInput{Spec: ranged, ViewMode: viewTable}, 0, nil, notALine},
		{"new, a number", nil, PatchTileInput{Spec: ranged, ViewMode: viewKPI}, 0, nil, notALine},

		{"an area, a line", area, PatchTileInput{ViewMode: viewLine}, viewLine, ranged, ""},
		{"an area, a table", area, PatchTileInput{ViewMode: viewTable}, viewTable, plain, ""},
		{"an area, another spec", area, PatchTileInput{Spec: other}, viewArea, other, ""},
		{"an area, another spec as a table", area, PatchTileInput{Spec: other, ViewMode: viewTable}, 0, nil, notALine},
		{"an area, the spec without it", area, PatchTileInput{Spec: plain}, viewArea, plain, ""},
		{"an area, its name", area, PatchTileInput{DisplayName: proto.String("Renamed")}, viewArea, ranged, ""},

		{"a table, the switch", table, PatchTileInput{Spec: ranged}, 0, nil, notALine},
		{"a table, the switch and a line", table, PatchTileInput{Spec: ranged, ViewMode: viewLine}, viewLine, ranged, ""},
		{"a top K, a trend with the switch", ranked, PatchTileInput{Spec: ranged}, viewLine, ranged, ""},
	} {
		t.Run(tc.name, tc.check)
	}
}
