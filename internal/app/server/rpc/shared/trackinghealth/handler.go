// Package trackinghealth serves shared.trackinghealth.v1, a project's tracking checks for the apps connected to it. /mcp
// exposes it as check_tracking_health.
package trackinghealth

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	sharedhealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
)

// checker is *coretrackinghealth.Service, except in tests.
type checker interface {
	Check(ctx context.Context, p coretrackinghealth.Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error)
}

type Server struct {
	service checker
}

func NewServer(service *coretrackinghealth.Service) *Server { return &Server{service: service} }

func (s *Server) GetTrackingHealth(
	ctx context.Context,
	_ *connect.Request[sharedhealthv1.GetTrackingHealthRequest],
) (*connect.Response[sharedhealthv1.GetTrackingHealthResponse], error) {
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
		// The service logged and recorded it. An assistant reads this and passes it on.
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not check this project's tracking health, try again in a moment"))
	}
	return connect.NewResponse(responseToRPC(resp)), nil
}
