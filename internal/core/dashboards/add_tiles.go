package dashboards

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// maxTileNameLen is the most characters a tile's display_name holds.
const maxTileNameLen = 150

// AddTiles appends tiles below a dashboard's own in a single transaction that
// holds the dashboard's row lock, and returns them as saved, in call order. Of
// a payload's Position it keeps only the size drawn there. A name the dashboard
// already uses takes a number. It works on a shared dashboard, as the app's Upsert does.
func (s *Service) AddTiles(ctx context.Context, projectID, dashboardID string, payloads []TilePayload) (added []dbread.DashboardTile, retErr error) {
	for i, p := range payloads {
		if insight, ok := p.Content.(InsightTile); ok {
			if err := checkFormulas(insight.Spec, fmt.Sprintf("tiles[%d]", i)); err != nil {
				return nil, err
			}
		}
	}

	attrs := []any{slog.String("project_id", projectID), slog.String("dashboard_id", dashboardID)}
	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		return nil, recordServiceError(ctx, "failed to begin add tiles transaction", err, attrs...)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			warn := append([]any{slogx.Error(rbErr)}, attrs...)
			if retErr != nil {
				warn = append(warn, slog.String("triggering_error", retErr.Error()))
			}
			slog.WarnContext(ctx, "failed to rollback add tiles transaction", warn...)
		}
	}()
	r := s.read.WithTx(tx)
	w := s.write.WithTx(tx)

	dashboard, err := r.LockDashboardByIDAndProjectID(ctx, dbread.LockDashboardByIDAndProjectIDParams{ID: dashboardID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDashboardNotFound
	}
	if err != nil {
		return nil, recordServiceError(ctx, "failed to lock dashboard to add tiles", err, attrs...)
	}
	stored, err := r.ListDashboardTilesByDashboardIDAndProjectID(ctx, dbread.ListDashboardTilesByDashboardIDAndProjectIDParams{
		DashboardID: dashboardID,
		ProjectID:   projectID,
	})
	if err != nil {
		return nil, recordServiceError(ctx, "failed to list tiles to add below", err, attrs...)
	}
	if len(stored)+len(payloads) > MaxDashboardTiles {
		return nil, ErrDashboardTileLimit
	}

	tiles := make([]patchTile, 0, len(stored)+len(payloads))
	taken := make(map[string]bool, len(stored)+len(payloads))
	for _, row := range stored {
		msg, err := TileToRPC(ctx, row)
		if err != nil {
			return nil, recordServiceError(ctx, "failed to decode stored tile to add below", err,
				append(attrs, slog.String("tile_id", row.ID))...)
		}
		tiles = append(tiles, patchTile{id: row.ID, payload: payloadFromTile(msg)})
		taken[strings.ToLower(row.DisplayName)] = true
	}
	for _, p := range payloads {
		p.DisplayName = freeTileName(p.DisplayName, taken)
		t := patchTile{}
		if p.Position != nil {
			// The size the app draws, in whole columns and at least two, so rounding
			// can't make neighbours overlap.
			_, _, columns, h := displayPosition(p.Position, minHeight(p))
			t.w, t.h = columns*UnitsPerColumn, h
			p.Position = nil
		}
		t.payload = p
		tiles = append(tiles, t)
	}
	placeNewTiles(tiles)

	added = make([]dbread.DashboardTile, len(payloads))
	for i, t := range tiles[len(stored):] {
		enc, err := t.payload.Encode()
		if err != nil {
			return nil, recordServiceError(ctx, "failed to encode tile payload to add", err, append(attrs, slog.Int("tile_index", i))...)
		}
		row, err := insertTileInTx(ctx, w, projectID, dashboardID, xid.New().String(), i, t.payload, enc)
		if err != nil {
			return nil, err
		}
		added[i] = dbread.DashboardTile(row)
	}
	// Moves update_time, so an Upsert that expects the older one is refused, not left to drop these tiles.
	if _, err := w.UpsertDashboardMetadata(ctx, dbwrite.UpsertDashboardMetadataParams{
		ID:                 dashboardID,
		ProjectID:          projectID,
		DisplayName:        dashboard.DisplayName,
		Description:        dashboard.Description,
		DefaultTimeRange:   dashboard.DefaultTimeRange,
		DefaultGranularity: dashboard.DefaultGranularity,
		TilesChanged:       true,
	}); err != nil {
		return nil, recordServiceError(ctx, "failed to move dashboard update_time after adding tiles", err, attrs...)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, recordServiceError(ctx, "failed to commit add tiles transaction", err, attrs...)
	}
	return added, nil
}

// freeTileName returns name, numbered from 2 when taken holds it, and adds the
// result to taken. Names clash without regard to case, as the table's index has it,
// and an empty one never does.
func freeTileName(name string, taken map[string]bool) string {
	free := name
	for n := 2; free != "" && taken[strings.ToLower(free)]; n++ {
		suffix := fmt.Sprintf(" (%d)", n)
		base := []rune(name)
		free = string(base[:min(len(base), maxTileNameLen-len(suffix))]) + suffix
	}
	taken[strings.ToLower(free)] = true
	return free
}
