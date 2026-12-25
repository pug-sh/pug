package dashboards

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// TestRenderedDashboardToRPC_CorruptTileDegradesGracefully pins that a tile whose
// stored row can't be re-decoded by the RPC encoder yields a per-tile error_message
// outcome rather than failing the whole QueryDashboard, matching renderInsightTile's
// per-tile handling of the same corruption. Sibling tiles still render.
func TestRenderedDashboardToRPC_CorruptTileDegradesGracefully(t *testing.T) {
	rd := RenderedDashboard{
		Dashboard: dbread.Dashboard{ID: "dash", DisplayName: "D"},
		Tiles: []RenderedTile{
			{
				// Insight row with no stored query: SetTileContent fails to encode it.
				Tile:         dbread.DashboardTile{ID: "bad", DashboardID: "dash", Kind: int16(TileKindInsight)},
				ErrorMessage: "insight tile is missing its query",
				ErrorReason:  commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY,
			},
			{
				Tile: dbread.DashboardTile{ID: "md", DashboardID: "dash", Kind: int16(TileKindMarkdown), MarkdownBody: pgtype.Text{String: "# hi", Valid: true}},
			},
			// Its query ran, but the row can't be encoded.
			{Tile: dbread.DashboardTile{ID: "ran", DashboardID: "dash", Kind: int16(TileKindInsight)}},
		},
	}

	msg := RenderedDashboardToRPC(context.Background(), rd)
	if len(msg.GetTiles()) != 3 {
		t.Fatalf("got %d tiles, want 3", len(msg.GetTiles()))
	}
	bad := msg.GetTiles()[0]
	if bad.GetErrorMessage() == "" || bad.GetErrorReason() != commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY {
		t.Errorf("corrupt insight tile: want non-empty error_message outcome and its reason, got %v", bad)
	}
	if ran := msg.GetTiles()[2]; ran.GetErrorMessage() == "" || ran.GetErrorReason() != commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL {
		t.Errorf("corrupt tile with no message of its own: want a general one and INTERNAL, got %v", ran)
	}
	if bad.GetTile().GetId() != "bad" {
		t.Errorf("corrupt tile id = %q, want structural tile preserved (id %q)", bad.GetTile().GetId(), "bad")
	}
	md := msg.GetTiles()[1]
	if md.GetTile().GetMarkdown().GetBody() != "# hi" {
		t.Errorf("sibling markdown tile failed to render: body = %q", md.GetTile().GetMarkdown().GetBody())
	}
	if md.HasErrorReason() {
		t.Errorf("sibling markdown tile has the reason %v", md.GetErrorReason())
	}
}

func TestRenderedDashboardToRPC_FailedTileSaysWhy(t *testing.T) {
	query, err := SpecMessageToMap(twoBadKinds())
	if err != nil {
		t.Fatal(err)
	}
	msg := RenderedDashboardToRPC(t.Context(), RenderedDashboard{Tiles: []RenderedTile{{
		Tile:         dbread.DashboardTile{ID: "slow", Kind: int16(TileKindInsight), InsightQuery: query},
		ErrorMessage: "too slow",
		ErrorReason:  commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW,
	}}})
	if tile := msg.GetTiles()[0]; tile.GetErrorMessage() != "too slow" || tile.GetErrorReason() != commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW {
		t.Errorf("tile = %v, want its message and reason", tile)
	}
}

// StructuralTileToRPC is the degraded encoder for a tile whose content can't be
// decoded; it still carries best-effort grid position so the FE can place the
// broken tile, and a malformed position degrades to nil rather than failing.
func TestStructuralTileToRPC_PositionBestEffort(t *testing.T) {
	t.Run("valid position carried through", func(t *testing.T) {
		tile := dbread.DashboardTile{
			ID:          "bad",
			DashboardID: "dash",
			Kind:        int16(TileKindInsight),
			Position:    map[string]any{"x": 1, "y": 2, "w": 6, "h": 3},
		}
		msg := StructuralTileToRPC(context.Background(), tile)
		if msg.GetPosition().GetW() != 6 || msg.GetPosition().GetH() != 3 {
			t.Errorf("position not carried through on degraded tile: got %v", msg.GetPosition())
		}
	})

	t.Run("malformed position degrades to nil", func(t *testing.T) {
		tile := dbread.DashboardTile{
			ID:          "bad",
			DashboardID: "dash",
			Kind:        int16(TileKindInsight),
			Position:    map[string]any{"w": "not-an-int"},
		}
		msg := StructuralTileToRPC(context.Background(), tile)
		if msg.GetPosition() != nil {
			t.Errorf("malformed position should degrade to nil, got %v", msg.GetPosition())
		}
		if msg.GetId() != "bad" {
			t.Errorf("structural tile id not preserved: %q", msg.GetId())
		}
	})
}

func TestSetTileContent_InsightHappyPath(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	q := map[string]any{"insightType": "INSIGHT_TYPE_TRENDS"}
	if err := SetTileContent(msg, "tile_abc", TileKindInsight, q, "", false); err != nil {
		t.Fatalf("SetTileContent insight: %v", err)
	}
	if !msg.HasInsight() {
		t.Fatalf("Content = %v, want insight", msg.WhichContent())
	}
	if msg.GetInsight().GetSpec() == nil {
		t.Fatal("Insight.Spec = nil, want non-nil")
	}
}

func TestSetTileContent_MarkdownHappyPath(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	if err := SetTileContent(msg, "tile_abc", TileKindMarkdown, nil, "# heading", true); err != nil {
		t.Fatalf("SetTileContent markdown: %v", err)
	}
	if !msg.HasMarkdown() {
		t.Fatalf("Content = %v, want markdown", msg.WhichContent())
	}
	if got := msg.GetMarkdown().GetBody(); got != "# heading" {
		t.Errorf("Markdown.Body = %q, want %q", got, "# heading")
	}
}

// Corruption-guard branches below pin the defensive checks in SetTileContent.
// The CHECK constraint on dashboard_tiles guarantees the payload column is
// non-null for each kind, so these branches only fire on data corruption or
// manual DB tinkering. If a future refactor drops a guard, these tests fail
// before the empty/missing payload reaches the client.

func TestSetTileContent_InsightNilQuery(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	err := SetTileContent(msg, "tile_abc", TileKindInsight, nil, "", false)
	if err == nil {
		t.Fatal("SetTileContent: expected error for nil insight query, got nil")
	}
	if !strings.Contains(err.Error(), "tile_abc") {
		t.Errorf("error %q missing tile ID", err)
	}
	if !strings.Contains(err.Error(), "missing query") {
		t.Errorf("error %q does not mention missing query", err)
	}
}

func TestSetTileContent_InsightEmptyQuery(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	err := SetTileContent(msg, "tile_abc", TileKindInsight, map[string]any{}, "", false)
	if err == nil {
		t.Fatal("SetTileContent: expected error for empty insight query map, got nil")
	}
	if !strings.Contains(err.Error(), "missing query") {
		t.Errorf("error %q does not mention missing query", err)
	}
}

func TestSetTileContent_MarkdownInvalidBody(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	// markdownValid=false means the DB column was SQL NULL, invalid for kind=markdown.
	err := SetTileContent(msg, "tile_abc", TileKindMarkdown, nil, "", false)
	if err == nil {
		t.Fatal("SetTileContent: expected error for invalid markdown body, got nil")
	}
	if !strings.Contains(err.Error(), "tile_abc") {
		t.Errorf("error %q missing tile ID", err)
	}
	if !strings.Contains(err.Error(), "missing body") {
		t.Errorf("error %q does not mention missing body", err)
	}
}

func TestSetTileContent_UnknownKind(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	err := SetTileContent(msg, "tile_abc", TileKind(99), nil, "", false)
	if err == nil {
		t.Fatal("SetTileContent: expected error for unknown kind, got nil")
	}
	if !strings.Contains(err.Error(), "tile_abc") {
		t.Errorf("error %q missing tile ID", err)
	}
	if !strings.Contains(err.Error(), "unknown tile kind") {
		t.Errorf("error %q does not mention unknown kind", err)
	}
}

// MarkdownEmptyBodyValid: markdown_valid=true with body="" is a legitimate
// (if proto-rejected) state: the empty string is a non-NULL value that the
// CHECK constraint accepts. SetTileContent must NOT treat valid+empty as
// corruption. (Proto-layer min_len: 1 catches the empty case before any RPC
// reaches the encoder.)
func TestSetTileContent_MarkdownEmptyBodyValid(t *testing.T) {
	msg := &dashboardsv1.DashboardTile{}
	if err := SetTileContent(msg, "tile_abc", TileKindMarkdown, nil, "", true); err != nil {
		t.Fatalf("SetTileContent markdown empty-but-valid: %v", err)
	}
	if !msg.HasMarkdown() {
		t.Fatalf("Content = %v, want markdown", msg.WhichContent())
	}
	if got := msg.GetMarkdown().GetBody(); got != "" {
		t.Errorf("Markdown.Body = %q, want empty string", got)
	}
}

func TestTileViewModeToRPC_DefaultsInsightToLine(t *testing.T) {
	got := TileViewModeToRPC(context.Background(), TileKindInsight, dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED.String())
	if got != dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE {
		t.Fatalf("TileViewModeToRPC(insight, unspecified) = %v, want LINE", got)
	}
}

func TestTileViewModeToRPC_CoercesMarkdownToUnspecified(t *testing.T) {
	got := TileViewModeToRPC(context.Background(), TileKindMarkdown, dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_GROUPED.String())
	if got != dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED {
		t.Fatalf("TileViewModeToRPC(markdown, bar) = %v, want UNSPECIFIED", got)
	}
}

// A view mode has to be listed in two independent switches (normalizedTileViewModeProto on the
// write path, TileViewModeToRPC on the read path), and a value missing from either silently
// degrades the tile to LINE rather than failing. Enumerating the enum descriptor instead of a
// hand-kept table is what makes the next mode added to the proto fail here rather than in
// production; the table this replaced covered only the read path.
func TestTileViewModeToRPC_AllInsightModes(t *testing.T) {
	values := dashboardsv1.DashboardTileViewMode(0).Descriptor().Values()
	for i := range values.Len() {
		value := values.Get(i)
		mode := dashboardsv1.DashboardTileViewMode(value.Number())
		// UNSPECIFIED is the one mode that must NOT round-trip: both paths default it to LINE,
		// covered by their own tests.
		if mode == dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED {
			continue
		}
		t.Run(strings.ToLower(string(value.Name())), func(t *testing.T) {
			if got := TileViewModeToRPC(context.Background(), TileKindInsight, mode.String()); got != mode {
				t.Errorf("TileViewModeToRPC(insight, %q) = %v, want %v", mode, got, mode)
			}
			if got := normalizedTileViewModeProto(TileKindInsight, mode); got != mode {
				t.Errorf("normalizedTileViewModeProto(insight, %v) = %v, want %v", mode, got, mode)
			}
		})
	}
}

// TestTileToRPC_EmitsCustomization guards that compare, thresholds, header,
// visualization, and position stored on the DB row are wired onto the proto
// message by the read-path encoder.
func TestTileToRPC_EmitsCustomization(t *testing.T) {
	enc := mustEncode(t, fullPayload())
	tile := dbread.DashboardTile{
		ID:            "tile_1",
		DashboardID:   "dash_1",
		Kind:          int16(enc.Kind),
		ViewMode:      enc.ViewMode,
		DisplayName:   "Card",
		Description:   "blurb",
		InsightQuery:  enc.InsightQuery,
		Compare:       enc.Compare,
		Thresholds:    enc.Thresholds,
		Header:        enc.Header,
		Visualization: enc.Visualization,
		Position:      enc.Position,
	}

	msg, err := TileToRPC(context.Background(), tile)
	if err != nil {
		t.Fatalf("TileToRPC: %v", err)
	}
	if msg.GetCompare() != dashboardsv1.ComparePeriod_COMPARE_PERIOD_PRIOR {
		t.Errorf("Compare = %v, want PRIOR", msg.GetCompare())
	}
	if len(msg.GetThresholds()) != 1 {
		t.Fatalf("Thresholds len = %d, want 1", len(msg.GetThresholds()))
	}
	if msg.GetThresholds()[0].GetOperator() != dashboardsv1.ThresholdRule_OPERATOR_GTE {
		t.Errorf("Threshold operator = %v, want GTE", msg.GetThresholds()[0].GetOperator())
	}
	if msg.GetHeader().GetIcon() != "📈" {
		t.Errorf("Header.Icon = %q, want 📈", msg.GetHeader().GetIcon())
	}
	if msg.GetVisualization().GetLogScale() != true {
		t.Errorf("Visualization.LogScale = %v, want true", msg.GetVisualization().GetLogScale())
	}
	if msg.GetPosition().GetW() != 4 || msg.GetPosition().GetH() != 3 {
		t.Errorf("Position = %v, want w=4 h=3", msg.GetPosition())
	}
}

// TestTileToRPC_EmitsViewMode guards that the read-path encoder actually wires
// view_mode onto the proto message (not just that the mapping helper is correct
// in isolation).
func TestTileToRPC_EmitsViewMode(t *testing.T) {
	tile := dbread.DashboardTile{
		ID:           "tile_1",
		DashboardID:  "dash_1",
		Kind:         int16(TileKindInsight),
		ViewMode:     dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA.String(),
		InsightQuery: map[string]any{"insightType": "INSIGHT_TYPE_TRENDS"},
	}
	msg, err := TileToRPC(context.Background(), tile)
	if err != nil {
		t.Fatalf("TileToRPC: %v", err)
	}
	if msg.GetViewMode() != dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA {
		t.Errorf("ViewMode = %v, want AREA", msg.GetViewMode())
	}
}
