// Package insightshares serves dashboard.insightshares.v1, a project's links to single charts.
package insightshares

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreinsightshares "github.com/pug-sh/pug/internal/core/insightshares"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
)

type Server struct {
	service *coreinsightshares.Service
}

func NewServer(service *coreinsightshares.Service) *Server {
	return &Server{service: service}
}

func (s *Server) List(ctx context.Context, _ *connect.Request[insightsharesv1.ListRequest]) (*connect.Response[insightsharesv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	shares, err := s.service.List(ctx, principal.Project.ID)
	if err != nil {
		return nil, shareError(err)
	}
	return connect.NewResponse(insightsharesv1.ListResponse_builder{InsightShares: shares}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[insightsharesv1.CreateRequest]) (*connect.Response[insightsharesv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	share, err := s.service.Create(ctx, principal.Project.ID, principal.Project.ReportingTimezone, caller.Customer.ID, req.Msg, time.Now())
	if err != nil {
		return nil, shareError(err)
	}
	return connect.NewResponse(insightsharesv1.CreateResponse_builder{InsightShare: share}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[insightsharesv1.UpdateRequest]) (*connect.Response[insightsharesv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	share, err := s.service.Update(ctx, principal.Project.ID, req.Msg)
	if err != nil {
		return nil, shareError(err)
	}
	return connect.NewResponse(insightsharesv1.UpdateResponse_builder{InsightShare: share}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[insightsharesv1.DeleteRequest]) (*connect.Response[insightsharesv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		return nil, shareError(err)
	}
	return connect.NewResponse(&insightsharesv1.DeleteResponse{}), nil
}

// shareError translates a service error for the page. The service logged and recorded any failure where it met it.
func shareError(err error) error {
	if chart, ok := errors.AsType[*coreinsightshares.InvalidChartError](err); ok {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, chart.Message)
	}
	switch {
	case errors.Is(err, coreinsightshares.ErrNotFound):
		return apperr.NotFound(apperr.ReasonInsightShareNotFound, "This project has no such link.")
	case errors.Is(err, coreinsightshares.ErrLimit):
		return apperr.FailedPrecondition(apperr.ReasonInsightShareLimitReached, fmt.Sprintf(
			"This project already has %d links to charts, the most it can have. Delete one to make room.", coreinsightshares.MaxPerProject))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
