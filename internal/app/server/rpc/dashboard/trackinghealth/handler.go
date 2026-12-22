// Package trackinghealth serves dashboard.trackinghealth.v1.TrackingHealthService.
package trackinghealth

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
)

// Server serves the checks. Role gating is enforced by rpc.AuthzInterceptor
// before any handler runs.
type Server struct {
	service *coretrackinghealth.Service
}

func NewServer(service *coretrackinghealth.Service) *Server {
	if service == nil {
		panic("trackinghealth: service is nil")
	}
	return &Server{service: service}
}

func (s *Server) GetTrackingHealth(
	ctx context.Context,
	_ *connect.Request[healthv1.GetTrackingHealthRequest],
) (*connect.Response[healthv1.GetTrackingHealthResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	p := principal.Project
	resp, err := s.service.Check(ctx, coretrackinghealth.Project{
		ID:         p.ID,
		CreateTime: p.CreateTime.Time,
		Timezone:   p.ReportingTimezone,
	}, time.Now())
	if err != nil {
		// The service logs and records at source, so the handler only translates;
		// the error interceptor answers a canceled request's fault as canceled.
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not check the project's tracking health"))
	}
	return connect.NewResponse(resp), nil
}
