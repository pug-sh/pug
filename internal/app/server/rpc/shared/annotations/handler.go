// Package annotations serves shared.annotations.v1, a project's chart notes for the apps connected to it.
package annotations

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1connect"
)

// defaultPageSize is List's page when the caller asks for none. It keeps a page well inside what assistants read in one
// result.
const defaultPageSize = 50

type Server struct {
	sharedannotationsv1connect.UnimplementedAnnotationsServiceHandler
	service *coreannotations.Service
}

func NewServer(service *coreannotations.Service) *Server { return &Server{service: service} }

func (s *Server) List(
	ctx context.Context,
	req *connect.Request[sharedannotationsv1.ListRequest],
) (*connect.Response[sharedannotationsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	pageSize := req.Msg.GetPageSize()
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	notes, next, err := s.service.List(ctx, principal.Project.ID, req.Msg.GetStartTime().AsTime(), req.Msg.GetEndTime().AsTime(),
		pageSize, req.Msg.GetPageToken())
	if err != nil {
		return nil, annotationError(err)
	}
	out := make([]*sharedannotationsv1.Annotation, len(notes))
	for i, n := range notes {
		out[i] = annotationToRPC(n)
	}
	return connect.NewResponse(sharedannotationsv1.ListResponse_builder{Annotations: out, NextPageToken: proto.String(next)}.Build()), nil
}

// annotationError translates a service error. The service logged and recorded any failure where it met it, so this has
// no context to record on.
func annotationError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
