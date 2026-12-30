package dashboards

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

func roDashboardToRPC(ctx context.Context, dashboard coredashboards.DashboardWithTiles) *dashboardsv1.Dashboard {
	tiles := make([]*dashboardsv1.DashboardTile, 0, len(dashboard.Tiles))
	for _, tile := range dashboard.Tiles {
		tiles = append(tiles, coredashboards.TileToRPC(ctx, tile))
	}
	out := dashboardsv1.Dashboard_builder{
		Id:                 proto.String(dashboard.Dashboard.ID),
		ProjectId:          proto.String(dashboard.Dashboard.ProjectID),
		DisplayName:        proto.String(dashboard.Dashboard.DisplayName),
		Description:        proto.String(dashboard.Dashboard.Description),
		CreateTime:         toTimestamp(dashboard.Dashboard.CreateTime.Time),
		UpdateTime:         toTimestamp(dashboard.Dashboard.UpdateTime.Time),
		Tiles:              tiles,
		DefaultTimeRange:   coredashboards.DashboardDefaultTimeRangePresetFromDB(ctx, dashboard.Dashboard.DefaultTimeRange).Enum(),
		DefaultGranularity: coredashboards.DashboardGranularityFromDB(ctx, dashboard.Dashboard.DefaultGranularity).Enum(),
	}.Build()
	// Share is non-nil only when enabled (DashboardWithTiles invariant), so a
	// presence check is sufficient; no need to re-check Enabled here.
	if dashboard.Share != nil {
		out.SetShareId(dashboard.Share.ShareToken)
		out.SetHasSharePassword(dashboard.Share.PasswordHash.Valid)
	}
	return out
}

// wDashboardToRPC encodes a freshly-created dashboard. The Tiles slice is
// intentionally absent: a brand-new dashboard has no tiles.
func wDashboardToRPC(ctx context.Context, dashboard dbwrite.Dashboard) *dashboardsv1.Dashboard {
	return dashboardsv1.Dashboard_builder{
		Id:                 proto.String(dashboard.ID),
		ProjectId:          proto.String(dashboard.ProjectID),
		DisplayName:        proto.String(dashboard.DisplayName),
		Description:        proto.String(dashboard.Description),
		CreateTime:         toTimestamp(dashboard.CreateTime.Time),
		UpdateTime:         toTimestamp(dashboard.UpdateTime.Time),
		DefaultTimeRange:   coredashboards.DashboardDefaultTimeRangePresetFromDB(ctx, dashboard.DefaultTimeRange).Enum(),
		DefaultGranularity: coredashboards.DashboardGranularityFromDB(ctx, dashboard.DefaultGranularity).Enum(),
	}.Build()
}

// tileInputsFromRPC translates a request's tiles, refusing one whose query is
// over the size limit. Its errors are ready to return.
func tileInputsFromRPC(ctx context.Context, dashboardID string, in []*dashboardsv1.DashboardTileInput) ([]coredashboards.UpsertTileInput, error) {
	tiles := make([]coredashboards.UpsertTileInput, 0, len(in))
	for i, t := range in {
		if err := coreinsights.CheckSpecSize(t.GetInsight().GetSpec()); err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, fmt.Sprintf("tiles[%d]: %v", i, err))
		}
		converted, err := upsertTileInputFromRPC(t)
		if err != nil {
			// protovalidate has already enforced oneof.required on the input;
			// reaching this branch means a proto change added a new content
			// kind without updating upsertTileInputFromRPC (schema drift), not
			// a client input bug. Map to CodeInternal so the alarm fires.
			slog.ErrorContext(ctx, "schema drift: unrecognized tile content",
				slogx.Error(err),
				slog.String("dashboard_id", dashboardID),
				slog.Int("tile_index", i),
			)
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		tiles = append(tiles, converted)
	}
	return tiles, nil
}

// upsertTileInputFromRPC translates a single proto DashboardTileInput to its
// service-layer counterpart. The content oneof discriminator drives the
// TileContent variant; protovalidate has already enforced oneof.required, so
// the default branch only trips on schema drift (a new content kind added to
// proto without an update here).
func upsertTileInputFromRPC(in *dashboardsv1.DashboardTileInput) (coredashboards.UpsertTileInput, error) {
	if in == nil {
		return coredashboards.UpsertTileInput{}, errors.New("nil tile input")
	}
	var content coredashboards.TileContent
	switch in.WhichContent() {
	case dashboardsv1.DashboardTileInput_Insight_case:
		content = coredashboards.InsightTile{Spec: in.GetInsight().GetSpec()}
	case dashboardsv1.DashboardTileInput_Markdown_case:
		content = coredashboards.MarkdownTile{Body: in.GetMarkdown().GetBody()}
	case dashboardsv1.DashboardTileInput_Unreadable_case:
		content = coredashboards.UnreadableTile{}
	case dashboardsv1.DashboardTileInput_Content_not_set_case:
		return coredashboards.UpsertTileInput{}, errors.New("unknown tile content")
	}
	return coredashboards.UpsertTileInput{
		ID: in.GetId(),
		Payload: coredashboards.TilePayload{
			DisplayName:   in.GetDisplayName(),
			Description:   in.GetDescription(),
			Content:       content,
			ViewMode:      in.GetViewMode(),
			Compare:       in.GetCompare(),
			Thresholds:    in.GetThresholds(),
			Header:        in.GetHeader(),
			Visualization: in.GetVisualization(),
			Position:      in.GetPosition(),
		},
	}, nil
}

func toTimestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
