package dashboards

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1/dashboardsv1connect"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
)

type Server struct {
	service  *coredashboards.Service
	insights *coreinsights.Service
	dashboardsv1connect.UnimplementedDashboardsServiceHandler
}

func NewServer(service *coredashboards.Service, insights *coreinsights.Service) *Server {
	if service == nil {
		panic("dashboards: service is nil")
	}
	if insights == nil {
		panic("dashboards: insights service is nil")
	}
	return &Server{
		service:  service,
		insights: insights,
	}
}

// serviceErrToConnect maps a non-sentinel service error to a connect error.
// Context cancellation / deadline arriving mid-request surface as wrapped
// pgx errors here, so the catch-all branch checks errors.Is before falling
// back to CodeInternal. Service layer has already logged + recorded the
// error path; we don't duplicate.
func serviceErrToConnect(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return rpc.ConnectCtxErr(err)
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func (s *Server) Create(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceCreateRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceCreateResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboard, err := s.service.CreateDashboard(ctx, principal.Project.ID, req.Msg.GetDisplayName(), req.Msg.GetDescription(), req.Msg.GetDefaultTimeRange(), req.Msg.GetDefaultGranularity())
	if err != nil {
		return nil, serviceErrToConnect(err)
	}

	return connect.NewResponse(dashboardsv1.DashboardsServiceCreateResponse_builder{
		Dashboard: wDashboardToRPC(ctx, dashboard),
	}.Build()), nil
}

func (s *Server) List(
	ctx context.Context,
	_ *connect.Request[dashboardsv1.DashboardsServiceListRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceListResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboards, err := s.service.ListDashboards(ctx, principal.Project.ID)
	if err != nil {
		return nil, serviceErrToConnect(err)
	}

	result := make([]*dashboardsv1.Dashboard, 0, len(dashboards))
	for _, dashboard := range dashboards {
		msg, err := roDashboardToRPC(ctx, dashboard)
		if err != nil {
			slog.ErrorContext(ctx, "failed to encode dashboard", slogx.Error(err), slog.String("dashboard_id", dashboard.Dashboard.ID))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		result = append(result, msg)
	}

	return connect.NewResponse(dashboardsv1.DashboardsServiceListResponse_builder{Dashboards: result}.Build()), nil
}

func (s *Server) Get(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceGetRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceGetResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboard, err := s.service.GetDashboard(ctx, principal.Project.ID, req.Msg.GetId())
	if err != nil {
		if errors.Is(err, coredashboards.ErrDashboardNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", req.Msg.GetId()))
		}
		return nil, serviceErrToConnect(err)
	}

	msg, err := roDashboardToRPC(ctx, dashboard)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode dashboard", slogx.Error(err), slog.String("dashboard_id", dashboard.Dashboard.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(dashboardsv1.DashboardsServiceGetResponse_builder{Dashboard: msg}.Build()), nil
}

func (s *Server) Update(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceUpdateRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceUpdateResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboard, err := s.service.UpdateDashboard(ctx, principal.Project.ID, req.Msg.GetId(), coredashboards.UpdateDashboardInput{
		DisplayName:        req.Msg.GetDisplayName(),
		Description:        req.Msg.GetDescription(),
		DefaultTimeRange:   req.Msg.GetDefaultTimeRange(),
		DefaultGranularity: req.Msg.GetDefaultGranularity(),
		IsPublic:           proto.ValueOrNil(req.Msg.HasIsPublic(), req.Msg.GetIsPublic),
	})
	if err != nil {
		if errors.Is(err, coredashboards.ErrDashboardNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", req.Msg.GetId()))
		}
		return nil, serviceErrToConnect(err)
	}

	msg, err := roDashboardToRPC(ctx, dashboard)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode dashboard", slogx.Error(err), slog.String("dashboard_id", dashboard.Dashboard.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(dashboardsv1.DashboardsServiceUpdateResponse_builder{Dashboard: msg}.Build()), nil
}

func (s *Server) Delete(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceDeleteRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceDeleteResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.service.DeleteDashboard(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		if errors.Is(err, coredashboards.ErrDashboardNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", req.Msg.GetId()))
		}
		return nil, serviceErrToConnect(err)
	}

	return connect.NewResponse(&dashboardsv1.DashboardsServiceDeleteResponse{}), nil
}

func (s *Server) Upsert(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceUpsertRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceUpsertResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	tiles, err := tileInputsFromRPC(ctx, req.Msg.GetId(), req.Msg.GetTiles())
	if err != nil {
		return nil, err
	}

	in := coredashboards.UpsertDashboardInput{
		DisplayName:        req.Msg.GetDisplayName(),
		Description:        req.Msg.GetDescription(),
		DefaultTimeRange:   req.Msg.GetDefaultTimeRange(),
		DefaultGranularity: req.Msg.GetDefaultGranularity(),
		Tiles:              tiles,
	}
	if req.Msg.HasExpectedUpdateTime() {
		expected := req.Msg.GetExpectedUpdateTime().AsTime()
		in.ExpectedUpdateTime = &expected
	}
	dashboard, err := s.service.UpsertDashboard(ctx, principal.Project.ID, req.Msg.GetId(), in)
	if err != nil {
		switch {
		case errors.Is(err, coredashboards.ErrDashboardChanged):
			return nil, apperr.FailedPrecondition(apperr.ReasonDashboardChanged, "the dashboard changed since you read it; read it again")
		case errors.Is(err, coredashboards.ErrDashboardNotFound):
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", req.Msg.GetId()))
		case errors.Is(err, coredashboards.ErrDashboardTileNotFound):
			return nil, apperr.NotFound(apperr.ReasonDashboardTileNotFound, "dashboard tile not found", apperr.Resource("dashboard", req.Msg.GetId()))
		case errors.Is(err, coredashboards.ErrDashboardTileDisplayNameConflict):
			return nil, apperr.AlreadyExists(apperr.ReasonDashboardTileNameConflict, "tile display name already in use")
		case errors.Is(err, coredashboards.ErrDuplicateUpsertTileID):
			return nil, apperr.Invalid(apperr.ReasonInvalidTileContent, "duplicate tile id in request")
		}
		if query, ok := errors.AsType[*coredashboards.TileQueryError](err); ok {
			return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, query.Message)
		}
		return nil, serviceErrToConnect(err)
	}

	msg, err := roDashboardToRPC(ctx, dashboard)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode upserted dashboard",
			slogx.Error(err),
			slog.String("dashboard_id", req.Msg.GetId()),
		)
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(dashboardsv1.DashboardsServiceUpsertResponse_builder{Dashboard: msg}.Build()), nil
}

func (s *Server) AddTiles(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceAddTilesRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceAddTilesResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboardID := req.Msg.GetDashboardId()
	tiles, err := tileInputsFromRPC(ctx, dashboardID, req.Msg.GetTiles())
	if err != nil {
		return nil, err
	}
	payloads := make([]coredashboards.TilePayload, len(tiles))
	for i, t := range tiles {
		payloads[i] = t.Payload
	}

	added, err := s.service.AddTiles(ctx, principal.Project.ID, dashboardID, payloads)
	if err != nil {
		switch {
		case errors.Is(err, coredashboards.ErrDashboardNotFound):
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", dashboardID))
		case errors.Is(err, coredashboards.ErrDashboardTileLimit):
			return nil, apperr.Invalid(apperr.ReasonDashboardTileLimit,
				fmt.Sprintf("a dashboard holds at most %d tiles", coredashboards.MaxDashboardTiles))
		case errors.Is(err, coredashboards.ErrDashboardTileDisplayNameConflict):
			return nil, apperr.AlreadyExists(apperr.ReasonDashboardTileNameConflict, "tile display name already in use")
		}
		if query, ok := errors.AsType[*coredashboards.TileQueryError](err); ok {
			return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, query.Message)
		}
		return nil, serviceErrToConnect(err)
	}

	result := make([]*dashboardsv1.DashboardTile, len(added))
	for i, tile := range added {
		msg, err := coredashboards.TileToRPC(ctx, tile)
		if err != nil {
			slog.ErrorContext(ctx, "failed to encode added tile",
				slogx.Error(err),
				slog.String("dashboard_id", dashboardID),
				slog.String("tile_id", tile.ID),
			)
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		result[i] = msg
	}
	return connect.NewResponse(dashboardsv1.DashboardsServiceAddTilesResponse_builder{Tiles: result}.Build()), nil
}

func (s *Server) QueryDashboard(
	ctx context.Context,
	req *connect.Request[dashboardsv1.DashboardsServiceQueryDashboardRequest],
) (*connect.Response[dashboardsv1.DashboardsServiceQueryDashboardResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	dashboard, err := s.service.GetDashboard(ctx, principal.Project.ID, req.Msg.GetDashboardId())
	if err != nil {
		if errors.Is(err, coredashboards.ErrDashboardNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard", req.Msg.GetDashboardId()))
		}
		return nil, serviceErrToConnect(err)
	}

	overrides := coredashboards.DashboardQueryOverrides{
		TimeRange:   req.Msg.GetTimeRange(),
		Granularity: req.Msg.GetGranularity(),
		// Server-authoritative: the project's stored reporting_timezone aligns the
		// resolved preset window and every tile's bucket boundaries; not a client knob.
		Timezone: principal.Project.ReportingTimezone,
	}
	rendered, err := coredashboards.RenderDashboard(ctx, s.insights, dashboard, overrides)
	if err != nil {
		// Only a request-level context cancellation/deadline reaches here; per-tile
		// failures are carried in each tile's outcome. Already recorded at source.
		return nil, serviceErrToConnect(err)
	}

	// RenderedDashboardToRPC degrades any undecodable tile to a per-tile error
	// outcome (recorded at source) rather than failing the whole response.
	return connect.NewResponse(dashboardsv1.DashboardsServiceQueryDashboardResponse_builder{
		Dashboard: coredashboards.RenderedDashboardToRPC(ctx, rendered),
	}.Build()), nil
}
