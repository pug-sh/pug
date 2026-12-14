// Package annotations serves the dashboard's project-scoped chart notes.
package annotations

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

type Server struct {
	service *coreannotations.Service
}

func NewServer(service *coreannotations.Service) *Server { return &Server{service: service} }

func (s *Server) List(ctx context.Context, req *connect.Request[annotationsv1.ListRequest]) (*connect.Response[annotationsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	notes, next, err := s.service.List(ctx, principal.Project.ID, req.Msg.GetStartTime().AsTime(), req.Msg.GetEndTime().AsTime(),
		req.Msg.GetPageSize(), req.Msg.GetPageToken())
	if err != nil {
		return nil, annotationError(ctx, err)
	}
	return connect.NewResponse(annotationsv1.ListResponse_builder{Annotations: notes, NextPageToken: proto.String(next)}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[annotationsv1.CreateRequest]) (*connect.Response[annotationsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	note, err := s.service.Create(ctx, principal.Project.ID, caller.Customer.ID, req.Msg.GetText(), req.Msg.GetStartTime().AsTime())
	if err != nil {
		return nil, annotationError(ctx, err)
	}
	return connect.NewResponse(annotationsv1.CreateResponse_builder{Annotation: note}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[annotationsv1.UpdateRequest]) (*connect.Response[annotationsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	note, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetText(), req.Msg.GetStartTime().AsTime())
	if err != nil {
		return nil, annotationError(ctx, err)
	}
	return connect.NewResponse(annotationsv1.UpdateResponse_builder{Annotation: note}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[annotationsv1.DeleteRequest]) (*connect.Response[annotationsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		return nil, annotationError(ctx, err)
	}
	return connect.NewResponse(&annotationsv1.DeleteResponse{}), nil
}

func annotationError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, coreannotations.ErrNotFound):
		return apperr.NotFound(apperr.ReasonAnnotationNotFound, "annotation not found")
	case errors.Is(err, coreannotations.ErrNotEditable):
		return apperr.FailedPrecondition(apperr.ReasonAnnotationNotEditable, "a burst note can be dismissed but not edited")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		slog.ErrorContext(ctx, "annotation operation failed", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
