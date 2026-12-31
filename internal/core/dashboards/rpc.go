package dashboards

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// RenderedDashboardToRPC encodes a rendered dashboard for RPC responses, without what maskTile takes out unless it was
// rendered for someone signed in.
func RenderedDashboardToRPC(ctx context.Context, rd RenderedDashboard) *dashboardsv1.RenderedDashboard {
	tiles := make([]*dashboardsv1.RenderedTile, 0, len(rd.Tiles))
	for _, rt := range rd.Tiles {
		tile := renderedTileToRPC(ctx, rt)
		if !rd.SignedIn {
			maskTile(tile)
		}
		tiles = append(tiles, tile)
	}
	return dashboardsv1.RenderedDashboard_builder{
		Id:                 proto.String(rd.Dashboard.ID),
		DisplayName:        proto.String(rd.Dashboard.DisplayName),
		Description:        proto.String(rd.Dashboard.Description),
		DefaultTimeRange:   DashboardDefaultTimeRangePresetFromDB(ctx, rd.Dashboard.DefaultTimeRange).Enum(),
		DefaultGranularity: DashboardGranularityFromDB(ctx, rd.Dashboard.DefaultGranularity).Enum(),
		CreateTime:         timestampToRPC(rd.Dashboard.CreateTime.Time),
		UpdateTime:         timestampToRPC(rd.Dashboard.UpdateTime.Time),
		Tiles:              tiles,
	}.Build()
}

// unreadableMessage is what a tile the server can't read says in place of its
// chart. Whoever opens a public link reads it, so it doesn't say why.
const unreadableMessage = "This chart can't be shown right now."

// renderedTileToRPC encodes one rendered tile. One the server can't read has that
// message as its outcome, even if its query ran.
func renderedTileToRPC(ctx context.Context, rt RenderedTile) *dashboardsv1.RenderedTile {
	msg := dashboardsv1.RenderedTile_builder{Tile: TileToRPC(ctx, rt.Tile)}.Build()
	switch {
	case msg.GetTile().HasUnreadable():
		msg.SetErrorMessage(unreadableMessage)
		msg.SetErrorReason(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY)
	case rt.ErrorMessage != "":
		msg.SetErrorMessage(rt.ErrorMessage)
		msg.SetErrorReason(rt.ErrorReason)
	case rt.Result != nil:
		msg.SetResult(proto.ValueOrDefault(rt.Result))
	}
	return msg
}

// TileToRPC encodes a stored dashboard tile row for RPC responses. A tile the
// server can't read, such as one with a chart kind or an option from a later
// release, comes back as unreadable with its name, description, position and view:
// it must not fail an answer about the rest of its dashboard, or about others.
func TileToRPC(ctx context.Context, tile dbread.DashboardTile) *dashboardsv1.DashboardTile {
	bare := func() *dashboardsv1.DashboardTile {
		return dashboardsv1.DashboardTile_builder{
			Id:          proto.String(tile.ID),
			DashboardId: proto.String(tile.DashboardID),
			DisplayName: proto.String(tile.DisplayName),
			Description: proto.String(tile.Description),
			CreateTime:  timestampToRPC(tile.CreateTime.Time),
			UpdateTime:  timestampToRPC(tile.UpdateTime.Time),
			ViewMode:    TileViewModeToRPC(ctx, TileKind(tile.Kind), tile.ViewMode).Enum(),
		}.Build()
	}
	msg := bare()
	err := SetTileContent(msg, tile.ID, TileKind(tile.Kind), tile.InsightQuery, tile.MarkdownBody.String, tile.MarkdownBody.Valid)
	if err == nil {
		err = setTileCustomization(ctx, msg, tile.Compare, tile.Thresholds, tile.Header, tile.Visualization, tile.Position)
	}
	if err == nil {
		return msg
	}

	LogUnreadableTileOnce(ctx, tile.ID, tile.InsightQuery, err)
	msg = bare()
	msg.SetUnreadable(&dashboardsv1.UnreadableTileContent{})
	var pos dashboardsv1.GridPosition
	if len(tile.Position) > 0 && MapToMessage(tile.Position, &pos) == nil {
		msg.SetPosition(&pos)
	}
	return msg
}

// setTileCustomization populates compare / thresholds / header / visualization /
// position on the response from the DB row's stored columns. Its errors are proto
// decoding failures (data corruption / schema drift).
func setTileCustomization(ctx context.Context, msg *dashboardsv1.DashboardTile, compare string, thresholds []byte, header, visualization, position map[string]any) error {
	msg.SetCompare(ComparePeriodFromDB(ctx, compare))

	rules, err := UnmarshalThresholds(thresholds)
	if err != nil {
		return fmt.Errorf("unmarshal thresholds: %w", err)
	}
	msg.SetThresholds(rules)

	if len(header) > 0 {
		var h dashboardsv1.TileHeader
		if err := MapStoredMessage(ctx, "dashboard_tiles.header", header, &h); err != nil {
			return fmt.Errorf("decode header: %w", err)
		}
		msg.SetHeader(&h)
	}
	if len(visualization) > 0 {
		var v dashboardsv1.VisualizationOptions
		if err := MapStoredMessage(ctx, "dashboard_tiles.visualization", visualization, &v); err != nil {
			return fmt.Errorf("decode visualization: %w", err)
		}
		msg.SetVisualization(&v)
	}
	if len(position) > 0 {
		var pos dashboardsv1.GridPosition
		if err := MapStoredMessage(ctx, "dashboard_tiles.position", position, &pos); err != nil {
			return fmt.Errorf("decode position: %w", err)
		}
		msg.SetPosition(&pos)
	}
	return nil
}

// SetTileContent populates the tile's content oneof from the raw DB columns,
// verifying the dashboard_tiles_kind_payload CHECK invariants. The CHECK
// constraint guarantees the appropriate payload column is non-NULL for each
// kind, so the missing-payload branches only trip on data corruption or
// manual DB tinkering, but failing loudly is safer than encoding garbage.
func SetTileContent(msg *dashboardsv1.DashboardTile, tileID string, kind TileKind, insightQuery map[string]any, markdownBody string, markdownValid bool) error {
	switch kind {
	case TileKindInsight:
		if len(insightQuery) == 0 {
			return fmt.Errorf("tile %s: insight tile row missing query", tileID)
		}
		spec, err := MapToSpecMessage(insightQuery)
		if err != nil {
			return err
		}
		msg.SetInsight(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build())
		return nil
	case TileKindMarkdown:
		if !markdownValid {
			return fmt.Errorf("tile %s: markdown tile row missing body", tileID)
		}
		msg.SetMarkdown(dashboardsv1.MarkdownTileContent_builder{Body: proto.String(markdownBody)}.Build())
		return nil
	default:
		return fmt.Errorf("tile %s: unknown tile kind %d", tileID, kind)
	}
}

// TileViewModeToRPC maps a stored view_mode string to the proto enum for the
// given tile kind.
func TileViewModeToRPC(ctx context.Context, kind TileKind, raw string) dashboardsv1.DashboardTileViewMode {
	switch kind {
	case TileKindInsight:
		value, ok := dashboardsv1.DashboardTileViewMode_value[raw]
		if !ok {
			if raw != "" {
				LogUnknownEnumOnce(ctx, "DashboardTileViewMode", "dashboard_tiles.view_mode", raw)
			}
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE
		}
		switch dashboardsv1.DashboardTileViewMode(value) {
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_GROUPED:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_GROUPED
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_TABLE:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_TABLE
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_KPI:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_KPI
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SANKEY:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SANKEY
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_PIE:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_PIE
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_MAP:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_MAP
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_HOW_OFTEN:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_HOW_OFTEN
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_WEEKDAY_HOUR:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_WEEKDAY_HOUR
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_NEW_AND_LOST:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_NEW_AND_LOST
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE
		default:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE
		}
	case TileKindMarkdown:
		return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED
	default:
		return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED
	}
}

func timestampToRPC(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
