// Package savedevents serves shared.savedevents.v1, a project's saved events for the app and for the assistants connected to
// it.
package savedevents

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coresavedevents "github.com/pug-sh/pug/internal/core/savedevents"
	savedeventsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1"
)

type Server struct{ service *coresavedevents.Service }

func NewServer(service *coresavedevents.Service) *Server { return &Server{service: service} }

func (s *Server) List(ctx context.Context, req *connect.Request[savedeventsv1.ListRequest]) (*connect.Response[savedeventsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := s.service.List(ctx, principal.Project.ID, req.Msg.GetShowDeleted())
	if err != nil {
		return nil, savedEventError(err, "")
	}
	events := make([]*savedeventsv1.SavedEvent, len(saved))
	for i, e := range saved {
		events[i] = savedEventToRPC(e)
		events[i].SetTileCount(int32(e.Tiles))
		events[i].SetLinkCount(int32(e.Links))
	}
	return connect.NewResponse(savedeventsv1.ListResponse_builder{SavedEvents: events}.Build()), nil
}

func (s *Server) Preview(ctx context.Context, req *connect.Request[savedeventsv1.PreviewRequest]) (*connect.Response[savedeventsv1.PreviewResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	preview, err := s.service.Preview(ctx, principal.Project.ID, req.Msg.GetEvents(), time.Now())
	if err != nil {
		return nil, savedEventError(err, "")
	}
	each := make([]*savedeventsv1.SavedEventCounts, len(preview.Each))
	for i, c := range preview.Each {
		each[i] = countsToRPC(c)
	}
	return connect.NewResponse(savedeventsv1.PreviewResponse_builder{
		Total: countsToRPC(preview.Total), Events: each, OverlappingUserCount: proto.Int64(preview.Several),
	}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[savedeventsv1.CreateRequest]) (*connect.Response[savedeventsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := s.service.Create(ctx, principal.Project.ID, req.Msg.GetDisplayName(), req.Msg.GetEvents())
	if err != nil {
		return nil, savedEventError(err, req.Msg.GetDisplayName())
	}
	return connect.NewResponse(savedeventsv1.CreateResponse_builder{SavedEvent: savedEventToRPC(saved)}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[savedeventsv1.UpdateRequest]) (*connect.Response[savedeventsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), version(req.Msg.GetEtag()), req.Msg.GetDisplayName(), req.Msg.GetEvents())
	if err != nil {
		return nil, savedEventError(err, req.Msg.GetDisplayName())
	}
	return connect.NewResponse(savedeventsv1.UpdateResponse_builder{SavedEvent: savedEventToRPC(saved)}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[savedeventsv1.DeleteRequest]) (*connect.Response[savedeventsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId(), version(req.Msg.GetEtag())); err != nil {
		return nil, savedEventError(err, "")
	}
	return connect.NewResponse(&savedeventsv1.DeleteResponse{}), nil
}

// version is the write an etag names. Validation holds one to at most 18 digits, so it always parses.
func version(etag string) int64 {
	v, _ := strconv.ParseInt(etag, 10, 64)
	return v
}

func savedEventToRPC(e coresavedevents.SavedEvent) *savedeventsv1.SavedEvent {
	saved := savedeventsv1.SavedEvent_builder{
		Id:          proto.String(e.ID),
		DisplayName: proto.String(e.DisplayName),
		Events:      e.Events,
		Etag:        proto.String(e.Etag()),
	}.Build()
	if !e.DeleteTime.IsZero() {
		saved.SetDeleteTime(timestamppb.New(e.DeleteTime))
	}
	return saved
}

func countsToRPC(c coresavedevents.Counts) *savedeventsv1.SavedEventCounts {
	return savedeventsv1.SavedEventCounts_builder{EventCount: proto.Int64(c.Events), UserCount: proto.Int64(c.Users)}.Build()
}

// savedEventError translates a service error into words for an assistant, which decides from them what to do next. name is
// the one that the request gives the saved event. The service logged and recorded any failure where it met it, so this has
// no context to record on.
func savedEventError(err error, name string) error {
	if invalid, ok := errors.AsType[*coresavedevents.InvalidError](err); ok {
		return apperr.Invalid(apperr.ReasonSavedEventInvalid, invalid.Message)
	}
	switch {
	case errors.Is(err, coresavedevents.ErrNotFound):
		return apperr.NotFound(apperr.ReasonSavedEventNotFound, "This project has no such saved event. Call list_saved_events for the current ones.")
	case errors.Is(err, coresavedevents.ErrChanged):
		return apperr.Aborted(apperr.ReasonSavedEventChanged,
			"The saved event changed since you read it. Read it again with list_saved_events, then send its new etag.")
	case errors.Is(err, coresavedevents.ErrLimit):
		return apperr.FailedPrecondition(apperr.ReasonSavedEventLimitReached, fmt.Sprintf(
			"This project already has %d saved events, the most it can have. Ask the person which one to change or delete.",
			coresavedevents.MaxPerProject))
	case errors.Is(err, coresavedevents.ErrNameTaken):
		return apperr.AlreadyExists(apperr.ReasonSavedEventNameTaken, fmt.Sprintf(
			"This project already has a saved event named %q. If an earlier call of yours got no answer, it may have saved this one: check with list_saved_events.",
			strings.TrimSpace(name)))
	case errors.Is(err, coresavedevents.ErrEventName):
		return apperr.AlreadyExists(apperr.ReasonSavedEventNameTaken, fmt.Sprintf(
			"This project has an event called %q, and a list of events can't tell the two apart. Pick another name.", strings.TrimSpace(name)))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return rpc.InsightErr(err)
	}
}
