// Package annotations serves shared.annotations.v1, a project's chart notes for the apps connected to it.
package annotations

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
)

// defaultPageSize is List's page when the caller asks for none. It keeps a page well inside what assistants read in one
// result.
const defaultPageSize = 50

type Server struct {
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
		out[i] = coreannotations.ToShared(n)
	}
	return connect.NewResponse(sharedannotationsv1.ListResponse_builder{Annotations: out, NextPageToken: proto.String(next)}.Build()), nil
}

func (s *Server) Create(
	ctx context.Context,
	req *connect.Request[sharedannotationsv1.CreateRequest],
) (*connect.Response[sharedannotationsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	note, err := s.service.Create(ctx, principal.Project.ID, caller.Customer.ID, personNote(req.Msg, principal.ClientHost))
	if err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(sharedannotationsv1.CreateResponse_builder{Annotation: coreannotations.ToShared(note)}.Build()), nil
}

func (s *Server) Update(
	ctx context.Context,
	req *connect.Request[sharedannotationsv1.UpdateRequest],
) (*connect.Response[sharedannotationsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	note, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetEtag(),
		personNote(req.Msg, principal.ClientHost), replaced(req.Msg))
	if err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(sharedannotationsv1.UpdateResponse_builder{Annotation: coreannotations.ToShared(note)}.Build()), nil
}

func (s *Server) Delete(
	ctx context.Context,
	req *connect.Request[sharedannotationsv1.DeleteRequest],
) (*connect.Response[sharedannotationsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetEtag()); err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(&sharedannotationsv1.DeleteResponse{}), nil
}

// noteRequest is what Create and Update both carry.
type noteRequest interface {
	GetText() string
	GetStartTime() *timestamppb.Timestamp
	HasEndTime() bool
	GetEndTime() *timestamppb.Timestamp
	GetOngoing() bool
	GetEmoji() string
	GetCategory() commonannotationsv1.Category
	GetUri() string
}

func personNote(r noteRequest, clientHost string) coreannotations.PersonNote {
	n := coreannotations.PersonNote{
		Text:       r.GetText(),
		Start:      r.GetStartTime().AsTime(),
		Ongoing:    r.GetOngoing(),
		Emoji:      r.GetEmoji(),
		Category:   r.GetCategory(),
		URI:        r.GetUri(),
		ClientHost: clientHost,
	}
	// An unset end_time would read as 1970, not as no end.
	if r.HasEndTime() {
		n.End = r.GetEndTime().AsTime()
	}
	return n
}

// replaced names the fields an Update replaces: the ones the request sets. end_time and ongoing both say whether the
// note is over, so sending either replaces both.
func replaced(r *sharedannotationsv1.UpdateRequest) coreannotations.Fields {
	over := r.HasEndTime() || r.HasOngoing()
	return coreannotations.Fields{
		Text: r.HasText(), Start: r.HasStartTime(), End: over, Ongoing: over,
		Emoji: r.HasEmoji(), Category: r.HasCategory(), URI: r.HasUri(),
	}
}

// annotationError translates a service error into words for an assistant, which decides from them what to do next. The
// service logged and recorded any failure where it met it, so this has no context to record on.
func annotationError(err error) error {
	switch {
	case errors.Is(err, coreannotations.ErrNotFound):
		return apperr.NotFound(apperr.ReasonAnnotationNotFound, "This project has no such note.")
	case errors.Is(err, coreannotations.ErrNotEditable):
		return apperr.FailedPrecondition(apperr.ReasonAnnotationNotEditable,
			"Pug wrote this note, so it can't be changed. It can be deleted.")
	case errors.Is(err, coreannotations.ErrUnsupportedEmoji):
		return apperr.Invalid(apperr.ReasonAnnotationEmojiUnsupported,
			"Pug can't draw that emoji. Send one emoji character, or leave emoji out.")
	case errors.Is(err, coreannotations.ErrChanged):
		return apperr.Aborted(apperr.ReasonAnnotationChanged,
			"The note changed since you read it. Read it again with list_annotations, then decide.")
	case errors.Is(err, coreannotations.ErrInvalidRange):
		return apperr.Invalid(apperr.ReasonAnnotationRangeInvalid,
			"A note ends 1 minute to 400 days after it starts, and with this change it wouldn't. Send a start_time and an end_time that fit.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
