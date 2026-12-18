package dashboards

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1/publicdashboardsv1connect"
)

type Server struct {
	service  *coredashboards.Service
	insights *coreinsights.Service
	publicdashboardsv1connect.UnimplementedSharedDashboardsServiceHandler
}

func NewServer(service *coredashboards.Service, insights *coreinsights.Service) *Server {
	if service == nil {
		panic("public dashboards: service is nil")
	}
	if insights == nil {
		panic("public dashboards: insights service is nil")
	}
	return &Server{
		service:  service,
		insights: insights,
	}
}

func (s *Server) Query(
	ctx context.Context,
	req *connect.Request[publicdashboardsv1.SharedDashboardsServiceQueryRequest],
) (*connect.Response[publicdashboardsv1.SharedDashboardsServiceQueryResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	dashboard, err := s.service.GetSharedDashboard(ctx, req.Msg.GetShareId())
	if err != nil {
		if errors.Is(err, coredashboards.ErrDashboardNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard_share", req.Msg.GetShareId()))
		}
		// Mid-request client disconnect maps to Canceled/DeadlineExceeded, matching
		// the authenticated handler rather than collapsing to a generic 500.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, rpc.ConnectCtxErr(err)
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	// Anyone can reload a public link, so without max_age it still takes an answer that isn't old yet.
	maxAge := req.Msg.GetMaxAge()
	if maxAge == nil {
		maxAge = durationpb.New(0)
	}
	overrides := coredashboards.DashboardQueryOverrides{
		TimeRange:   req.Msg.GetTimeRange(),
		Granularity: req.Msg.GetGranularity(),
		Timezone:    dashboard.ReportingTimezone,
		MaxAge:      maxAge,
	}
	rendered, err := coredashboards.RenderDashboard(ctx, s.insights, dashboard.DashboardWithTiles, overrides)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, rpc.ConnectCtxErr(err)
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(publicdashboardsv1.SharedDashboardsServiceQueryResponse_builder{
		Dashboard:         coredashboards.RenderedDashboardToRPC(ctx, rendered),
		ReportingTimezone: proto.String(dashboard.ReportingTimezone),
	}.Build()), nil
}
