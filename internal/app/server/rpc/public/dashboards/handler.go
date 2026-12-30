package dashboards

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1/publicdashboardsv1connect"
	"github.com/pug-sh/pug/internal/geo"
)

type Server struct {
	service  *coredashboards.Service
	insights *coreinsights.Service
	gate     *sharelinks.Gate
	publicdashboardsv1connect.UnimplementedSharedDashboardsServiceHandler
}

func NewServer(service *coredashboards.Service, insights *coreinsights.Service, gate *sharelinks.Gate) *Server {
	if service == nil {
		panic("public dashboards: service is nil")
	}
	if insights == nil {
		panic("public dashboards: insights service is nil")
	}
	if gate == nil {
		panic("public dashboards: gate is nil")
	}
	return &Server{
		service:  service,
		insights: insights,
		gate:     gate,
	}
}

func (s *Server) Query(
	ctx context.Context,
	req *connect.Request[publicdashboardsv1.SharedDashboardsServiceQueryRequest],
) (*connect.Response[publicdashboardsv1.SharedDashboardsServiceQueryResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	dashboard, err := s.service.GetSharedDashboard(ctx, req.Msg.GetShareId(), s.gate.Viewer(req.Msg.GetViewerToken()))
	if err != nil {
		return nil, linkErrToConnect(err, req.Msg.GetShareId())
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

func (s *Server) Unlock(
	ctx context.Context,
	req *connect.Request[publicdashboardsv1.SharedDashboardsServiceUnlockRequest],
) (*connect.Response[publicdashboardsv1.SharedDashboardsServiceUnlockResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	link, err := s.service.SharedLink(ctx, req.Msg.GetShareId())
	if err != nil {
		return nil, linkErrToConnect(err, req.Msg.GetShareId())
	}
	token, end, err := s.gate.Unlock(ctx, link, req.Msg.GetPassword(), geo.ClientIP(req.Header()))
	if err != nil {
		return nil, linkErrToConnect(err, req.Msg.GetShareId())
	}

	return connect.NewResponse(publicdashboardsv1.SharedDashboardsServiceUnlockResponse_builder{
		ViewerToken: &token,
		ExpireTime:  timestamppb.New(end),
	}.Build()), nil
}

// linkErrToConnect answers whoever has a link that didn't open. Until they are in, that is all it says: nothing about
// the dashboard, or whose it is.
func linkErrToConnect(err error, shareID string) error {
	switch {
	case errors.Is(err, coredashboards.ErrDashboardNotFound):
		return apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard_share", shareID))
	case errors.Is(err, sharelinks.ErrLocked):
		return apperr.PermissionDenied(apperr.ReasonSharePasswordRequired, "this link needs a password")
	case errors.Is(err, sharelinks.ErrWrongPassword):
		return apperr.PermissionDenied(apperr.ReasonSharePasswordWrong, "that isn't this link's password")
	case errors.Is(err, sharelinks.ErrTooManyTries):
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonShareUnlockLimit, "too many wrong passwords for this link, so try again later")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Mid-request client disconnect maps to Canceled/DeadlineExceeded, matching
		// the authenticated handler rather than collapsing to a generic 500.
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
