package dashboards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// laterKind is a chart kind this server doesn't know, as it meets one after going
// back to an older release.
const laterKind = "INSIGHT_TYPE_FROM_LATER"

const cantBeShown = "This chart can't be shown right now."

// fullRow is a stored tile with every column filled.
func fullRow(t *testing.T) dbread.DashboardTile {
	t.Helper()
	enc := mustEncode(t, fullPayload())
	return dbread.DashboardTile{
		ID: "tile", DashboardID: "dash", DisplayName: "Card", Description: "blurb",
		Kind: int16(enc.Kind), ViewMode: enc.ViewMode, InsightQuery: enc.InsightQuery, MarkdownBody: enc.MarkdownBody,
		Compare: enc.Compare, Thresholds: enc.Thresholds, Header: enc.Header, Visualization: enc.Visualization, Position: enc.Position,
	}
}

func TestATileItCantReadSaysSo(t *testing.T) {
	retention, err := SpecMessageToMap(lifetimeValueSpec())
	if err != nil {
		t.Fatal(err)
	}
	retention["retentionFromLater"] = true
	for name, change := range map[string]func(*dbread.DashboardTile){
		"a chart kind it doesn't know": func(r *dbread.DashboardTile) { r.InsightQuery["insightType"] = laterKind },
		"an option it doesn't know":    func(r *dbread.DashboardTile) { r.InsightQuery["fromLater"] = true },
		"an option's value it doesn't know": func(r *dbread.DashboardTile) {
			r.InsightQuery["events"] = []any{map[string]any{"aggregation": "AGGREGATION_TYPE_FROM_LATER"}}
		},
		"a retention option from later":    func(r *dbread.DashboardTile) { r.InsightQuery = retention },
		"no query":                         func(r *dbread.DashboardTile) { r.InsightQuery = nil },
		"a tile kind it doesn't know":      func(r *dbread.DashboardTile) { r.Kind = 3 },
		"thresholds that aren't a list":    func(r *dbread.DashboardTile) { r.Thresholds = []byte(`{}`) },
		"a header of another shape":        func(r *dbread.DashboardTile) { r.Header = map[string]any{"icon": 5} },
		"a visualization of another shape": func(r *dbread.DashboardTile) { r.Visualization = map[string]any{"logScale": "yes"} },
		"a position of another shape":      func(r *dbread.DashboardTile) { r.Position = map[string]any{"w": "wide"} },
	} {
		t.Run(name, func(t *testing.T) {
			row := fullRow(t)
			change(&row)
			want := dashboardsv1.DashboardTile_builder{
				Id: proto.String("tile"), DashboardId: proto.String("dash"), DisplayName: proto.String("Card"), Description: proto.String("blurb"),
				ViewMode: viewLine.Enum(), Position: gridPos(1, 2, 4, 3), Unreadable: &dashboardsv1.UnreadableTileContent{},
			}.Build()
			if row.Kind == 3 {
				want.SetViewMode(viewNone)
			}
			if row.Position["w"] == "wide" {
				want.ClearPosition()
			}
			if got := tileMessage(t, row); !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}

func TestRenderDashboard_ATileItCantReadHasNoResult(t *testing.T) {
	event := eventQuery("page_view")
	event.SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
	segmentation, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(), Events: []*insightsv1.EventQuery{event},
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	insight := func(id string, query map[string]any) dbread.DashboardTile {
		return dbread.DashboardTile{ID: id, Kind: int16(TileKindInsight), InsightQuery: query}
	}
	badHeader := insight("its header", segmentation)
	badHeader.Header = map[string]any{"icon": 5}
	rendered, err := RenderDashboard(t.Context(), insightsOver(scalarConn{value: 7}), DashboardWithTiles{Tiles: []dbread.DashboardTile{
		insight("its kind", map[string]any{"insightType": laterKind}),
		insight("no query", nil),
		badHeader,
		insight("fine", segmentation),
	}}, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard: %v", err)
	}
	tiles := RenderedDashboardToRPC(t.Context(), rendered).GetTiles()
	if len(tiles) != 4 {
		t.Fatalf("got %d tiles, want 4", len(tiles))
	}
	for _, tile := range tiles[:3] {
		if !tile.GetTile().HasUnreadable() || tile.HasResult() || tile.GetErrorMessage() != cantBeShown ||
			tile.GetErrorReason() != commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY {
			t.Errorf("tile %q = %v, want it unreadable, with the message and no result", tile.GetTile().GetId(), tile)
		}
	}
	if fine := tiles[3]; fine.GetResult().GetSegmentation().GetTotal() != 7 {
		t.Errorf("the tile beside them = %v, want its result", fine)
	}
}

// Every view of the board, and of its public link, reads the tile again.
func TestATileItCantReadIsLoggedOnce(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Once per process, so -count=2 needs new names.
	run := xid.New().String()
	insight := func(id, key string, value any) dbread.DashboardTile {
		query := map[string]any{"insightType": "INSIGHT_TYPE_TRENDS"}
		query[key] = value
		return dbread.DashboardTile{ID: run + id, Kind: int16(TileKindInsight), InsightQuery: query}
	}
	board := DashboardWithTiles{Tiles: []dbread.DashboardTile{
		insight("1", "insightType", run), insight("2", "insightType", run),
		insight("3", "fromLater", true), insight("4", "fromLater", true),
	}}
	for range 3 {
		rendered, err := RenderDashboard(t.Context(), nil, board, DashboardQueryOverrides{})
		if err != nil {
			t.Fatalf("RenderDashboard: %v", err)
		}
		RenderedDashboardToRPC(t.Context(), rendered)
	}

	var got []string
	for line := range strings.Lines(logs.String()) {
		var record struct {
			Level, Value string
			TileID       string `json:"tile_id"`
			Error        any
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if record.Level != "WARN" || record.TileID != "" && record.Error == nil {
			t.Errorf("logged %s, want a warning that says what is wrong", line)
		}
		got = append(got, record.Value+record.TileID)
	}
	slices.Sort(got)
	if want := []string{run, run + "3", run + "4"}; !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q: the kind once, and each tile with an option it doesn't know", got, want)
	}
}

// laterBoard is a saved board whose tiles hold what this server doesn't know.
type laterBoard struct {
	svc                 *Service
	projectID           string
	dash                dbread.Dashboard
	broken, later, note dbread.DashboardTile
}

// seedLaterBoard saves a board with a tile it can't read (broken), one it can but for its view and
// some options (later), and a note.
func seedLaterBoard(t *testing.T) laterBoard {
	t.Helper()
	svc, projectID := newPatchTestService(t)
	full := fullPayload()
	full.Position = gridPos(0, 0, 36, 22)
	seeded := seedBoard(t, svc, projectID,
		UpsertTileInput{Payload: full},
		UpsertTileInput{Payload: chart("Later", viewArea, gridPos(36, 0, 36, 22))},
		UpsertTileInput{Payload: TilePayload{DisplayName: "Note", Content: MarkdownTile{Body: "Old"}, Position: gridPos(0, 22, 36, 16)}},
	)
	b := laterBoard{svc: svc, projectID: projectID, dash: seeded.Dashboard}
	b.exec(t, `update dashboard_tiles set insight_query = insight_query || jsonb_build_object('insightType', $2::text) where id = $1`, seeded.Tiles[0].ID, laterKind)
	b.exec(t, `update dashboard_tiles set view_mode = 'DASHBOARD_TILE_VIEW_MODE_FROM_LATER', compare = 'COMPARE_PERIOD_FROM_LATER',
		thresholds = '[{"value": 5, "fromLater": 1}]', header = '{"fromLater": 1}', visualization = '{"suffix": "x", "fromLater": 1}',
		position = position || '{"fromLater": 1}' where id = $1`, seeded.Tiles[1].ID)
	_, tiles := b.load(t)
	b.broken, b.later, b.note = tiles[seeded.Tiles[0].ID], tiles[seeded.Tiles[1].ID], tiles[seeded.Tiles[2].ID]
	return b
}

func (b laterBoard) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := b.svc.pgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (b laterBoard) load(t *testing.T) (dbread.Dashboard, map[string]dbread.DashboardTile) {
	t.Helper()
	return loadBoard(t, b.svc, b.projectID, b.dash.ID)
}

// stored is a tile's whole row as Postgres prints it, its hash and update_time included.
func (b laterBoard) stored(t *testing.T, id string) string {
	t.Helper()
	var row string
	if err := b.svc.pgW.QueryRow(t.Context(), `select row_to_json(t)::text from dashboard_tiles t where id = $1`, id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// save is the app's save of the board with tiles.
func (b laterBoard) save(tiles ...UpsertTileInput) (DashboardWithTiles, error) {
	return b.svc.UpsertDashboard(context.Background(), b.projectID, b.dash.ID, UpsertDashboardInput{
		DisplayName: b.dash.DisplayName, Description: b.dash.Description,
		DefaultTimeRange:   commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS,
		DefaultGranularity: insightsv1.Granularity_GRANULARITY_DAY,
		Tiles:              tiles,
	})
}

// goForward has the server read the broken tile, as a later release does.
func (b laterBoard) goForward(t *testing.T) {
	t.Helper()
	b.exec(t, `update dashboard_tiles set insight_query = insight_query || '{"insightType": "INSIGHT_TYPE_TRENDS"}' where id = $1`, b.broken.ID)
}

// patch is an assistant's edit of the board that sends one tile.
func (b laterBoard) patch(t *testing.T, tile PatchTileInput) error {
	t.Helper()
	dash, _ := b.load(t)
	_, err := b.svc.PatchDashboard(t.Context(), b.projectID, PatchDashboardInput{
		ID: b.dash.ID, UpdateTime: dash.UpdateTime.Time, Tiles: []PatchTileInput{tile},
	})
	return err
}

// sentUnreadable is a tile as the app sends it back after it came as unreadable.
func sentUnreadable(row dbread.DashboardTile, position *dashboardsv1.GridPosition) UpsertTileInput {
	return UpsertTileInput{ID: row.ID, Payload: TilePayload{
		DisplayName: row.DisplayName, Description: row.Description, Content: UnreadableTile{}, Position: position,
	}}
}

func (b laterBoard) noteInput(body string) UpsertTileInput {
	return UpsertTileInput{ID: b.note.ID, Payload: TilePayload{DisplayName: "Note", Content: MarkdownTile{Body: body}, Position: gridPos(0, 22, 36, 16)}}
}

func TestUpsertDashboard_KeepsATileItCantRead(t *testing.T) {
	b := seedLaterBoard(t)
	before := b.stored(t, b.broken.ID)

	saved, err := b.save(b.noteInput("New"), sentUnreadable(b.broken, gridPos(0, 0, 36, 22)))
	if err != nil {
		t.Fatalf("UpsertDashboard: %v", err)
	}
	if got := b.stored(t, b.broken.ID); got != before {
		t.Errorf("the save changed the tile:\n got %s\nwant %s", got, before)
	}
	if len(saved.Tiles) != 2 || saved.Tiles[0].MarkdownBody.String != "New" || saved.Tiles[1].ID != b.broken.ID {
		t.Fatalf("saved = %+v, want the changed note, then the tile", saved.Tiles)
	}

	again, err := b.save(b.noteInput("New"), sentUnreadable(b.broken, gridPos(0, 0, 36, 22)))
	if err != nil {
		t.Fatalf("UpsertDashboard again: %v", err)
	}
	if !again.Dashboard.UpdateTime.Time.Equal(saved.Dashboard.UpdateTime.Time) {
		t.Error("a save that changes nothing moved the dashboard's update_time")
	}
}

// A tab can hold a tile as unreadable while the server has gone forward and reads it again.
func TestUpsertDashboard_KeepsAReadableTileSentAsUnreadable(t *testing.T) {
	b := seedLaterBoard(t)
	b.goForward(t)
	_, tiles := b.load(t)
	if msg := tileMessage(t, tiles[b.broken.ID]); !msg.HasInsight() {
		t.Fatalf("tile = %v, want one the server can read", msg)
	}
	before := b.stored(t, b.broken.ID)

	if _, err := b.save(sentUnreadable(b.broken, gridPos(0, 0, 36, 22)), b.noteInput("New")); err != nil {
		t.Fatalf("UpsertDashboard: %v", err)
	}
	if got := b.stored(t, b.broken.ID); got != before {
		t.Errorf("the save changed the tile:\n got %s\nwant %s", got, before)
	}

	renamed := sentUnreadable(b.broken, nil)
	renamed.Payload.DisplayName = "Renamed"
	saved, err := b.save(renamed, b.noteInput("New"))
	if err != nil {
		t.Fatalf("UpsertDashboard renaming it: %v", err)
	}
	got, want := saved.Tiles[0], tiles[b.broken.ID]
	want.DisplayName, want.PayloadHash, want.UpdateTime = "Renamed", got.PayloadHash, got.UpdateTime
	if !reflect.DeepEqual(got, want) {
		t.Errorf("renamed:\n got %+v\nwant %+v", got, want)
	}
}

// A save as unreadable leaves a hash that isn't the content's, so the next save can't
// go by the hash alone to see that nothing changed.
func TestUpsertDashboard_WritesNothingWhenTheTileIsUnchangedSince(t *testing.T) {
	for name, readable := range map[string]bool{"it could read the tile": true, "only a later release can": false} {
		t.Run(name, func(t *testing.T) {
			b := seedLaterBoard(t)
			if readable {
				b.goForward(t)
			}
			renamed := sentUnreadable(b.broken, nil)
			renamed.Payload.DisplayName = "Renamed"
			if _, err := b.save(renamed); err != nil {
				t.Fatalf("UpsertDashboard renaming it: %v", err)
			}
			if !readable {
				b.goForward(t)
			}

			dash, tiles := b.load(t)
			before := b.stored(t, b.broken.ID)
			saved, err := b.save(UpsertTileInput{ID: b.broken.ID, Payload: payloadFromTile(tileMessage(t, tiles[b.broken.ID]))})
			if err != nil {
				t.Fatalf("UpsertDashboard: %v", err)
			}
			if got := b.stored(t, b.broken.ID); got != before {
				t.Errorf("the save wrote the tile again:\n got %s\nwant %s", got, before)
			}
			if !saved.Dashboard.UpdateTime.Time.Equal(dash.UpdateTime.Time) {
				t.Error("a save that changes nothing moved the dashboard's update_time")
			}
		})
	}
}

func TestUpsertDashboard_RenamesAndMovesATileItCantRead(t *testing.T) {
	b := seedLaterBoard(t)
	b.exec(t, `update dashboard_tiles set header = '{"icon": 5}' where id = $1`, b.note.ID)
	dash, tiles := b.load(t)
	want := []dbread.DashboardTile{tiles[b.broken.ID], tiles[b.note.ID]}
	sent := []UpsertTileInput{sentUnreadable(want[0], gridPos(0, 0, 36, 22)), sentUnreadable(want[1], gridPos(0, 22, 36, 16))}
	for _, step := range []struct {
		name   string
		change func(*TilePayload, *dbread.DashboardTile)
	}{
		{"name", func(p *TilePayload, row *dbread.DashboardTile) {
			row.DisplayName += " 2"
			p.DisplayName = row.DisplayName
			p.ViewMode = viewBar // of what is sent, only the name, description and position count
		}},
		{"description", func(p *TilePayload, row *dbread.DashboardTile) {
			p.Description, row.Description = "Described", "Described"
		}},
		{"position", func(p *TilePayload, row *dbread.DashboardTile) {
			p.Position = gridPos(36, 40, 36, 30)
			row.Position = map[string]any{"x": 36.0, "y": 40.0, "w": 36.0, "h": 30.0}
		}},
		{"name again, with no position", func(p *TilePayload, row *dbread.DashboardTile) {
			row.DisplayName = strings.TrimSuffix(row.DisplayName, " 2")
			p.DisplayName, p.Position = row.DisplayName, nil
		}},
	} {
		for i := range sent {
			step.change(&sent[i].Payload, &want[i])
		}
		saved, err := b.save(sent...)
		if err != nil {
			t.Fatalf("%s: UpsertDashboard: %v", step.name, err)
		}
		if saved.Dashboard.UpdateTime.Time.Equal(dash.UpdateTime.Time) {
			t.Errorf("%s: the save left the dashboard's update_time", step.name)
		}
		dash = saved.Dashboard
		for i, got := range saved.Tiles {
			if bytes.Equal(got.PayloadHash, want[i].PayloadHash) || got.UpdateTime.Time.Equal(want[i].UpdateTime.Time) {
				t.Errorf("%s: the tile kept its hash or its update_time", step.name)
			}
			want[i].PayloadHash, want[i].UpdateTime = got.PayloadHash, got.UpdateTime
			if !reflect.DeepEqual(got, want[i]) {
				t.Errorf("%s: stored:\n got %+v\nwant %+v", step.name, got, want[i])
			}
		}
	}
}

func TestUpsertDashboard_UnreadableNeedsAStoredTile(t *testing.T) {
	b := seedLaterBoard(t)
	before := b.stored(t, b.note.ID)
	elsewhere := sentUnreadable(b.broken, nil)
	elsewhere.ID = "another tile"
	if _, err := b.save(b.noteInput("New"), elsewhere); !errors.Is(err, ErrDashboardTileNotFound) {
		t.Errorf("an unknown id: err = %v, want ErrDashboardTileNotFound", err)
	}
	fresh := sentUnreadable(b.broken, nil)
	fresh.ID = ""
	if _, err := b.save(b.noteInput("New"), fresh); err == nil {
		t.Error("a new tile was saved without content")
	}
	if got := b.stored(t, b.note.ID); got != before {
		t.Errorf("a refused save changed the note to %s", got)
	}
}

func TestPatchDashboard_LeavesATileItDoesNotNameAsStored(t *testing.T) {
	b := seedLaterBoard(t)
	broken, later := b.stored(t, b.broken.ID), b.stored(t, b.later.ID)

	// Another window, so every query it can read is checked again.
	res, err := b.svc.PatchDashboard(t.Context(), b.projectID, PatchDashboardInput{
		ID: b.dash.ID, UpdateTime: b.dash.UpdateTime.Time,
		DefaultTimeRange: commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS.Enum(),
		Tiles:            []PatchTileInput{{ID: b.note.ID, Markdown: proto.String("New")}, {Markdown: proto.String("Added")}},
	})
	if err != nil {
		t.Fatalf("PatchDashboard: %v", err)
	}
	if got := b.stored(t, b.broken.ID); got != broken {
		t.Errorf("the edit changed the tile it can't read:\n got %s\nwant %s", got, broken)
	}
	if got := b.stored(t, b.later.ID); got != later {
		t.Errorf("the edit changed a tile it doesn't name:\n got %s\nwant %s", got, later)
	}
	_, tiles := b.load(t)
	if got := tiles[b.note.ID].MarkdownBody.String; got != "New" || len(tiles) != 4 {
		t.Errorf("note = %q on a board of %d tiles, want the change and the new tile", got, len(tiles))
	}
	if pos := tileMessage(t, tiles[res.TileIDs[1]]).GetPosition(); !proto.Equal(pos, gridPos(0, 38, 24, 16)) {
		t.Errorf("new tile at %v, want below the others", pos)
	}
}

func TestPatchDashboard_EditsWhatItCanOfATileItCantRead(t *testing.T) {
	b := seedLaterBoard(t)
	before := b.stored(t, b.broken.ID)
	edit := func(change PatchTileInput) error {
		change.ID = b.broken.ID
		return b.patch(t, change)
	}

	for name, change := range map[string]PatchTileInput{
		"spec":     {DisplayName: proto.String("Renamed"), Spec: trendsSpec("signup")},
		"markdown": {DisplayName: proto.String("Renamed"), Markdown: proto.String("Text")},
		"chart":    {DisplayName: proto.String("Renamed"), ViewMode: viewBar},
	} {
		invalid, ok := errors.AsType[*InvalidTileError](edit(change))
		want := "tile " + b.broken.ID + " can't be shown right now, so only its display_name, description and position can change"
		if !ok || invalid.Message != want {
			t.Errorf("%s: err = %v, want %q", name, invalid, want)
		}
	}
	if err := edit(PatchTileInput{}); err != nil {
		t.Errorf("an edit without a change: %v", err)
	}
	if got := b.stored(t, b.broken.ID); got != before {
		t.Fatalf("refused and empty edits changed the tile:\n got %s\nwant %s", got, before)
	}

	if err := edit(PatchTileInput{DisplayName: proto.String("Renamed"), Description: proto.String("Described"), Position: gridPos(0, 60, 72, 15)}); err != nil {
		t.Fatalf("PatchDashboard: %v", err)
	}
	_, tiles := b.load(t)
	want := b.broken
	want.DisplayName, want.Description = "Renamed", "Described"
	want.Position = map[string]any{"x": 0.0, "y": 60.0, "w": 72.0, "h": 15.0}
	got := tiles[b.broken.ID]
	want.PayloadHash, want.UpdateTime = got.PayloadHash, got.UpdateTime
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored:\n got %+v\nwant %+v", got, want)
	}
	if position, ok := errors.AsType[*TilePositionError](edit(PatchTileInput{Position: gridPos(36, 0, 36, 22)})); !ok {
		t.Errorf("a move onto another tile: err = %v, want a *TilePositionError", position)
	}

	dash, _ := b.load(t)
	if _, err := b.svc.PatchDashboard(t.Context(), b.projectID, PatchDashboardInput{
		ID: b.dash.ID, UpdateTime: dash.UpdateTime.Time, Remove: []string{b.broken.ID},
	}); err != nil {
		t.Fatalf("PatchDashboard removing it: %v", err)
	}
	if _, tiles := b.load(t); len(tiles) != 2 {
		t.Errorf("%d tiles left, want 2", len(tiles))
	}
}

// What the server can't read of a tile stays, whatever else of the tile an edit changes.
func TestPatchDashboard_KeepsWhatItCantReadOfATileItChanges(t *testing.T) {
	b := seedLaterBoard(t)
	before := b.stored(t, b.later.ID)
	if err := b.patch(t, PatchTileInput{ID: b.later.ID}); err != nil {
		t.Fatalf("an edit without a change: %v", err)
	}
	if got := b.stored(t, b.later.ID); got != before {
		t.Errorf("an edit without a change wrote the tile:\n got %s\nwant %s", got, before)
	}

	want := b.later
	purchases := InsightTile{Spec: trendsSpec("purchase")}
	for _, edit := range []struct {
		of     string
		change PatchTileInput
		apply  func()
	}{
		{"name", PatchTileInput{DisplayName: proto.String("Renamed")}, func() { want.DisplayName = "Renamed" }},
		{"query", PatchTileInput{Spec: purchases.Spec}, func() { want.InsightQuery = mustEncode(t, TilePayload{Content: purchases}).InsightQuery }},
		{"position", PatchTileInput{Position: gridPos(36, 0, 36, 30)}, func() { want.Position = map[string]any{"x": 36.0, "y": 0.0, "w": 36.0, "h": 30.0} }},
		{"view", PatchTileInput{ViewMode: viewBar}, func() { want.ViewMode = viewBar.String() }},
	} {
		edit.change.ID = b.later.ID
		if err := b.patch(t, edit.change); err != nil {
			t.Fatalf("a change of its %s: %v", edit.of, err)
		}
		edit.apply()
		_, tiles := b.load(t)
		got := tiles[b.later.ID]
		want.PayloadHash, want.UpdateTime = got.PayloadHash, got.UpdateTime
		if !reflect.DeepEqual(got, want) {
			t.Errorf("after a change of its %s:\n got %+v\nwant %+v", edit.of, got, want)
		}
	}
}

// A server that can read such an option can drop it again after that edit.
func TestUpsertDashboard_DropsWhatAPatchKept(t *testing.T) {
	b := seedLaterBoard(t)
	if err := b.patch(t, PatchTileInput{ID: b.later.ID, DisplayName: proto.String("Renamed")}); err != nil {
		t.Fatalf("PatchDashboard: %v", err)
	}
	_, tiles := b.load(t)
	saved, err := b.save(UpsertTileInput{ID: b.later.ID, Payload: payloadFromTile(tileMessage(t, tiles[b.later.ID]))})
	if err != nil {
		t.Fatalf("UpsertDashboard: %v", err)
	}
	if got, want := saved.Tiles[0].Visualization, map[string]any{"suffix": "x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("visualization = %v, want %v", got, want)
	}
}

func TestAddTiles_BelowATileItCantRead(t *testing.T) {
	b := seedLaterBoard(t)
	b.exec(t, `update dashboard_tiles set position = '{"x": 0, "y": 50, "w": 36, "h": 22}' where id = $1`, b.broken.ID)
	before := b.stored(t, b.broken.ID)
	added, err := b.svc.AddTiles(t.Context(), b.projectID, b.dash.ID, []TilePayload{chart("card", viewLine, nil)})
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}
	if pos := tileMessage(t, added[0]).GetPosition(); added[0].DisplayName != "card (2)" || !proto.Equal(pos, gridPos(0, 72, 36, 22)) {
		t.Errorf("added %q at %v, want it numbered and below the lowest tile", added[0].DisplayName, pos)
	}
	if got := b.stored(t, b.broken.ID); got != before {
		t.Errorf("AddTiles changed the tile:\n got %s\nwant %s", got, before)
	}
}

// A new tile goes below the others, so it could cover one whose position can't be read.
func TestNewTilesNeedEveryPosition(t *testing.T) {
	b := seedLaterBoard(t)
	b.exec(t, `update dashboard_tiles set position = '{"w": "wide"}' where id = $1`, b.broken.ID)
	add := func() error {
		_, err := b.svc.AddTiles(t.Context(), b.projectID, b.dash.ID, []TilePayload{chart("Added", viewLine, nil)})
		return err
	}
	if add() == nil {
		t.Error("AddTiles added a tile")
	}
	if b.patch(t, PatchTileInput{Markdown: proto.String("Added")}) == nil {
		t.Error("PatchDashboard added a tile")
	}
	if _, tiles := b.load(t); len(tiles) != 3 {
		t.Errorf("%d tiles, want the 3 there were", len(tiles))
	}

	if err := b.patch(t, PatchTileInput{ID: b.note.ID, Markdown: proto.String("New")}); err != nil {
		t.Errorf("an edit that adds no tile: %v", err)
	}
	if err := b.patch(t, PatchTileInput{ID: b.broken.ID, Position: gridPos(0, 60, 72, 15)}); err != nil {
		t.Errorf("a new position for the tile: %v", err)
	}
	if err := add(); err != nil {
		t.Errorf("AddTiles once every position can be read: %v", err)
	}
}
