// Package ideas serves shared.ideas.v1, a project's ideas and what their tests found, for the apps connected to it. /mcp
// exposes it as list_ideas.
package ideas

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	sharedideasv1 "github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1"
)

// lister is *coreideas.Service, except in tests.
type lister interface {
	List(ctx context.Context, projectID string) ([]*ideasv1.Idea, error)
}

type Server struct {
	service lister
}

func NewServer(service *coreideas.Service) *Server { return &Server{service: service} }

func (s *Server) List(
	ctx context.Context,
	_ *connect.Request[sharedideasv1.ListRequest],
) (*connect.Response[sharedideasv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := s.service.List(ctx, principal.Project.ID)
	if err != nil {
		// The service logged and recorded it. An assistant reads this and passes it on.
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not read this project's ideas, try again in a moment"))
	}
	now := time.Now()
	ideas := make([]*sharedideasv1.Idea, len(saved))
	for i, idea := range saved {
		ideas[i] = ideaToRPC(idea, now)
	}
	return connect.NewResponse(sharedideasv1.ListResponse_builder{Ideas: ideas}.Build()), nil
}
