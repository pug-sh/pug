package dashboards

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreinsightshares "github.com/pug-sh/pug/internal/core/insightshares"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1/publicdashboardsv1connect"
	"github.com/pug-sh/pug/internal/geo"
)

type Server struct {
	service  *coredashboards.Service
	charts   *coreinsightshares.Service
	insights *coreinsights.Service
	gate     *sharelinks.Gate
	publicdashboardsv1connect.UnimplementedSharedDashboardsServiceHandler
}

func NewServer(service *coredashboards.Service, charts *coreinsightshares.Service, insights *coreinsights.Service, gate *sharelinks.Gate) *Server {
	if service == nil {
		panic("public dashboards: service is nil")
	}
	if charts == nil {
		panic("public dashboards: chart links service is nil")
	}
	if insights == nil {
		panic("public dashboards: insights service is nil")
	}
	if gate == nil {
		panic("public dashboards: gate is nil")
	}
	return &Server{
		service:  service,
		charts:   charts,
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

	// A share_id is a dashboard's link or one chart's.
	viewer := s.gate.Viewer(req.Msg.GetViewerToken())
	dashboard, err := s.service.GetSharedDashboard(ctx, req.Msg.GetShareId(), viewer)
	if errors.Is(err, coredashboards.ErrDashboardNotFound) {
		return s.queryChart(ctx, req.Msg, viewer)
	}
	if err != nil {
		return nil, linkErrToConnect(err, req.Msg.GetShareId())
	}
	res, err := s.render(ctx, dashboard.DashboardWithTiles, coredashboards.DashboardQueryOverrides{
		TimeRange:   req.Msg.GetTimeRange(),
		Granularity: req.Msg.GetGranularity(),
		Timezone:    dashboard.ReportingTimezone,
	}, req.Msg.GetMaxAge())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (s *Server) queryChart(
	ctx context.Context,
	req *publicdashboardsv1.SharedDashboardsServiceQueryRequest,
	viewer sharelinks.Viewer,
) (*connect.Response[publicdashboardsv1.SharedDashboardsServiceQueryResponse], error) {
	chart, err := s.charts.Open(ctx, req.GetShareId(), viewer, time.Now())
	if err != nil {
		return nil, linkErrToConnect(err, req.GetShareId())
	}
	overrides, err := chart.Query(req.GetTimeRange(), req.GetGranularity())
	if err != nil {
		return nil, linkErrToConnect(err, req.GetShareId())
	}
	res, err := s.render(ctx, chart.Dashboard, overrides, req.GetMaxAge())
	if err != nil {
		return nil, err
	}
	res.GetDashboard().ClearDefaultTimeRange() // its dates are in single_chart
	single := publicdashboardsv1.SingleChart_builder{
		TimeRange:        chart.TimeRange,
		AllowDateChanges: &chart.AllowDateChanges,
	}.Build()
	if chart.RollingRange != commonv1.RollingRange_ROLLING_RANGE_UNSPECIFIED {
		single.SetRollingRange(chart.RollingRange)
	}
	res.SetSingleChart(single)
	return connect.NewResponse(res), nil
}

// render draws a link's dashboard. Anyone can reload a public link, so without max_age it still takes an answer that isn't
// old yet.
func (s *Server) render(
	ctx context.Context,
	dashboard coredashboards.DashboardWithTiles,
	overrides coredashboards.DashboardQueryOverrides,
	maxAge *durationpb.Duration,
) (*publicdashboardsv1.SharedDashboardsServiceQueryResponse, error) {
	if maxAge == nil {
		maxAge = durationpb.New(0)
	}
	overrides.MaxAge = maxAge
	rendered, err := coredashboards.RenderDashboard(ctx, s.insights, dashboard, overrides)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, rpc.ConnectCtxErr(err)
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return publicdashboardsv1.SharedDashboardsServiceQueryResponse_builder{
		Dashboard:         coredashboards.RenderedDashboardToRPC(ctx, rendered),
		ReportingTimezone: proto.String(overrides.Timezone),
	}.Build(), nil
}

func (s *Server) Unlock(
	ctx context.Context,
	req *connect.Request[publicdashboardsv1.SharedDashboardsServiceUnlockRequest],
) (*connect.Response[publicdashboardsv1.SharedDashboardsServiceUnlockResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	link, err := s.service.SharedLink(ctx, req.Msg.GetShareId())
	if errors.Is(err, coredashboards.ErrDashboardNotFound) {
		link, err = s.charts.SharedLink(ctx, req.Msg.GetShareId())
	}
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
// the dashboard or the chart, or whose it is.
func linkErrToConnect(err error, shareID string) error {
	switch {
	case errors.Is(err, coredashboards.ErrDashboardNotFound), errors.Is(err, coreinsightshares.ErrNotFound):
		return apperr.NotFound(apperr.ReasonDashboardNotFound, "dashboard not found", apperr.Resource("dashboard_share", shareID))
	case errors.Is(err, sharelinks.ErrLocked):
		return apperr.PermissionDenied(apperr.ReasonSharePasswordRequired, "this link needs a password")
	case errors.Is(err, sharelinks.ErrWrongPassword):
		return apperr.PermissionDenied(apperr.ReasonSharePasswordWrong, "that isn't this link's password")
	case errors.Is(err, sharelinks.ErrTooManyTries):
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonShareUnlockLimit, "too many wrong passwords for this link, so try again later")
	case errors.Is(err, coreinsightshares.ErrDatesFixed):
		return apperr.FailedPrecondition(apperr.ReasonShareDatesFixed, "this link shows only its own dates")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Mid-request client disconnect maps to Canceled/DeadlineExceeded, matching
		// the authenticated handler rather than collapsing to a generic 500.
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
