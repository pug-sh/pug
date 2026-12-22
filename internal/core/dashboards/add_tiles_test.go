package dashboards

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func chart(name string, view dashboardsv1.DashboardTileViewMode, size *dashboardsv1.GridPosition) TilePayload {
	return TilePayload{DisplayName: name, Content: InsightTile{Spec: trendsSpec("signup")}, ViewMode: view, Position: size}
}

func assertNoOverlap(t *testing.T, tiles map[string]dbread.DashboardTile) {
	t.Helper()
	placed := make([]patchTile, 0, len(tiles))
	for _, row := range tiles {
		placed = append(placed, patchTile{id: row.ID, label: row.DisplayName, payload: payloadFromTile(tileMessage(t, row))})
	}
	for i := range placed {
		for j := range i {
			if placed[i].rect().overlaps(placed[j].rect()) {
				t.Errorf("%q overlaps %q", placed[i].label, placed[j].label)
			}
		}
	}
}

func TestAddTiles_AppendsBelowAndKeepsTheRest(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	ctx := context.Background()
	seeded := seedBoard(t, svc, projectID,
		UpsertTileInput{Payload: chart("Old", viewArea, gridPos(36, 4, 36, 30))},
		// The app draws a tile with no position at its fallback spot.
		markdownInput("Notes"),
	)
	if _, err := svc.UpdateDashboard(ctx, projectID, seeded.Dashboard.ID, UpdateDashboardInput{
		DisplayName: "Board", DefaultTimeRange: commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_90_DAYS,
		DefaultGranularity: insightsv1.Granularity_GRANULARITY_WEEK, IsPublic: proto.Bool(true),
	}); err != nil {
		t.Fatalf("share: %v", err)
	}
	before, tilesBefore := loadBoard(t, svc, projectID, seeded.Dashboard.ID)

	copied := chart("Copied", viewBar, gridPos(60, 500, 24, 40))
	copied.Description = "From another board"
	copied.Compare = dashboardsv1.ComparePeriod_COMPARE_PERIOD_PRIOR
	copied.Visualization = dashboardsv1.VisualizationOptions_builder{Suffix: proto.String(" users"), Decimals: proto.Int32(0)}.Build()
	copied.Header = dashboardsv1.TileHeader_builder{HideTitle: proto.Bool(true)}.Build()
	copied.Thresholds = []*dashboardsv1.ThresholdRule{dashboardsv1.ThresholdRule_builder{
		Operator: dashboardsv1.ThresholdRule_OPERATOR_GTE.Enum(), Value: proto.Float64(5), Tone: dashboardsv1.ThresholdRule_TONE_GOOD.Enum(),
	}.Build()}
	added, err := svc.AddTiles(ctx, projectID, seeded.Dashboard.ID, []TilePayload{
		copied, chart("New", viewLine, nil), chart("Short", viewLine, gridPos(0, 0, 12, 16)),
	})
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}

	after, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
	if len(added) != 3 || len(tiles) != 5 {
		t.Fatalf("got %d added and %d tiles, want 3 and 5", len(added), len(tiles))
	}
	first := tileMessage(t, tiles[added[0].ID])
	// Two columns fit to the right of x 60, so that is the width the app drew. The
	// chart without a size takes its row's height, and one with a size keeps it.
	for i, want := range []*dashboardsv1.GridPosition{gridPos(0, 34, 12, 40), gridPos(12, 34, 36, 40), gridPos(48, 34, 12, 16)} {
		if got := tileMessage(t, tiles[added[i].ID]).GetPosition(); !proto.Equal(got, want) {
			t.Errorf("tile %d placed at %v, want %v", i, got, want)
		}
	}
	if first.GetDisplayName() != "Copied" || first.GetDescription() != "From another board" || first.GetViewMode() != viewBar ||
		first.GetCompare() != copied.Compare || !proto.Equal(first.GetVisualization(), copied.Visualization) ||
		!proto.Equal(first.GetHeader(), copied.Header) || len(first.GetThresholds()) != 1 || !proto.Equal(first.GetThresholds()[0], copied.Thresholds[0]) ||
		!proto.Equal(first.GetInsight().GetSpec(), trendsSpec("signup")) {
		t.Errorf("saved tile = %v", first)
	}
	assertNoOverlap(t, tiles)
	for id, row := range tilesBefore {
		if !tiles[id].UpdateTime.Time.Equal(row.UpdateTime.Time) {
			t.Errorf("AddTiles rewrote tile %q", row.DisplayName)
		}
	}
	if after.DisplayName != before.DisplayName || after.Description != before.Description || after.DefaultTimeRange != before.DefaultTimeRange ||
		after.DefaultGranularity != before.DefaultGranularity {
		t.Errorf("dashboard = %+v, want its settings kept from %+v", after, before)
	}
}

func TestAddTiles_NeverOverlapsWhateverTheSizes(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	seeded := seedBoard(t, svc, projectID, UpsertTileInput{Payload: chart("Short", viewLine, gridPos(0, 0, 36, 3))})
	var payloads []TilePayload
	for i, size := range []*dashboardsv1.GridPosition{
		gridPos(0, 0, 1, 1), gridPos(0, 0, 7, 20), gridPos(5, 0, 20, 2), nil, gridPos(0, 0, 40, 9), gridPos(0, 0, 31, 9), gridPos(0, 0, 72, 800),
	} {
		payloads = append(payloads, chart(fmt.Sprintf("Tile %d", i), viewLine, size))
	}
	payloads = append(payloads, chart("KPI", viewKPI, gridPos(0, 0, 18, 9)))
	added, err := svc.AddTiles(context.Background(), projectID, seeded.Dashboard.ID, payloads)
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}
	if h := tileMessage(t, added[len(added)-1]).GetPosition().GetH(); h != 9 {
		t.Errorf("a KPI 9 rows high was saved %d high", h)
	}
	_, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
	if len(tiles) != len(payloads)+1 {
		t.Fatalf("got %d tiles", len(tiles))
	}
	assertNoOverlap(t, tiles)
}

func TestAddTiles_NumbersATakenName(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	long := strings.Repeat("é", maxTileNameLen)
	seeded := seedBoard(t, svc, projectID, markdownInput("Signups"), markdownInput("signups (2)"), markdownInput(long), markdownInput(""))
	added, err := svc.AddTiles(context.Background(), projectID, seeded.Dashboard.ID, []TilePayload{
		chart("SIGNUPS", viewLine, nil), chart("New", viewLine, nil), chart("new", viewLine, nil), chart("", viewLine, nil), chart(long, viewLine, nil),
	})
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}
	want := []string{"SIGNUPS (3)", "New", "new (2)", "", strings.Repeat("é", maxTileNameLen-4) + " (2)"}
	for i, row := range added {
		if row.DisplayName != want[i] {
			t.Errorf("tile %d is named %q, want %q", i, row.DisplayName, want[i])
		}
	}
}

func TestAddTiles_RefusesAnOlderEditorsSave(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	ctx := context.Background()
	seeded := seedBoard(t, svc, projectID, markdownInput("Notes"))
	read := seeded.Dashboard.UpdateTime.Time

	added, err := svc.AddTiles(ctx, projectID, seeded.Dashboard.ID, []TilePayload{chart("New", viewLine, nil)})
	if err != nil {
		t.Fatalf("AddTiles: %v", err)
	}
	_, err = svc.UpsertDashboard(ctx, projectID, seeded.Dashboard.ID, UpsertDashboardInput{DisplayName: "Board", ExpectedUpdateTime: &read})
	if !errors.Is(err, ErrDashboardChanged) {
		t.Fatalf("err = %v, want ErrDashboardChanged", err)
	}
	_, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
	if tiles[added[0].ID].DisplayName != "New" {
		t.Error("the older save dropped the added tile")
	}
	assertNoOverlap(t, tiles)
}

func TestAddTiles_SavesNothingWhenRefused(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	full := make([]UpsertTileInput, MaxDashboardTiles-1)
	for i := range full {
		full[i] = markdownInput(fmt.Sprintf("Note %d", i))
	}
	badFormula := trendsSpec("signup")
	badFormula.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("B / A")}.Build()})

	for name, tc := range map[string]struct {
		stored  []UpsertTileInput
		project string
		add     []TilePayload
		check   func(error) bool
	}{
		"past the tile limit": {stored: full, add: []TilePayload{chart("a", viewLine, nil), chart("b", viewLine, nil)},
			check: func(err error) bool { return errors.Is(err, ErrDashboardTileLimit) }},
		"a formula past the last event": {add: []TilePayload{chart("a", viewLine, nil), {Content: InsightTile{Spec: badFormula}}},
			check: func(err error) bool {
				query, ok := errors.AsType[*TileQueryError](err)
				return ok && strings.Contains(query.Message, "tiles[1]")
			}},
		"a second tile that can't be encoded": {add: []TilePayload{chart("a", viewLine, nil), {Content: InsightTile{Spec: trendsSpec("\xff")}}},
			check: func(err error) bool { return err != nil }},
		"another project's dashboard": {project: "00000000000000000000", add: []TilePayload{chart("a", viewLine, nil)},
			check: func(err error) bool { return errors.Is(err, ErrDashboardNotFound) }},
	} {
		t.Run(name, func(t *testing.T) {
			seeded := seedBoard(t, svc, projectID, tc.stored...)
			caller := projectID
			if tc.project != "" {
				caller = tc.project
			}
			if _, err := svc.AddTiles(context.Background(), caller, seeded.Dashboard.ID, tc.add); !tc.check(err) {
				t.Errorf("err = %v", err)
			}
			after, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
			if len(tiles) != len(tc.stored) || !after.UpdateTime.Time.Equal(seeded.Dashboard.UpdateTime.Time) {
				t.Errorf("a refused call left %d tiles and update_time %v", len(tiles), after.UpdateTime.Time.Format(time.RFC3339Nano))
			}
		})
	}
}

// Two calls at once each keep their tile: the row lock makes the second place
// its own below the first's.
func TestAddTiles_Concurrent(t *testing.T) {
	svc, projectID := newPatchTestService(t)
	seeded := seedBoard(t, svc, projectID)
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			_, err := svc.AddTiles(context.Background(), projectID, seeded.Dashboard.ID, []TilePayload{chart("Signups", viewLine, nil)})
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("AddTiles: %v", err)
		}
	}
	_, tiles := loadBoard(t, svc, projectID, seeded.Dashboard.ID)
	if len(tiles) != cap(errs) {
		t.Errorf("got %d tiles, want %d", len(tiles), cap(errs))
	}
	assertNoOverlap(t, tiles)
}
