// Package audiences serves the dashboard's project-scoped audience API.
package audiences

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreaudiences "github.com/pug-sh/pug/internal/core/audiences"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

type Server struct {
	service *coreaudiences.Service
}

func NewServer(service *coreaudiences.Service) *Server { return &Server{service: service} }

func (s *Server) Create(ctx context.Context, req *connect.Request[audiencesv1.CreateRequest]) (*connect.Response[audiencesv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	audience, err := s.service.Create(ctx, principal.Project.ID, req.Msg.GetName(), req.Msg.GetRuleSet())
	if err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(audiencesv1.CreateResponse_builder{Audience: audience}.Build()), nil
}

func (s *Server) Get(ctx context.Context, req *connect.Request[audiencesv1.GetRequest]) (*connect.Response[audiencesv1.GetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	audience, err := s.service.Get(ctx, principal.Project.ID, req.Msg.GetId())
	if err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(audiencesv1.GetResponse_builder{Audience: audience}.Build()), nil
}

func (s *Server) List(ctx context.Context, req *connect.Request[audiencesv1.ListRequest]) (*connect.Response[audiencesv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	audiences, next, err := s.service.List(ctx, principal.Project.ID, req.Msg.GetPageToken(), req.Msg.GetPageSize())
	if err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(audiencesv1.ListResponse_builder{
		Audiences:     audiences,
		NextPageToken: proto.String(next),
	}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[audiencesv1.UpdateRequest]) (*connect.Response[audiencesv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	audience, err := s.service.Update(ctx, principal.Project.ID, msg.GetId(), msg.GetRevision(), msg.GetName(), msg.GetRuleSet())
	if err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(audiencesv1.UpdateResponse_builder{Audience: audience}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[audiencesv1.DeleteRequest]) (*connect.Response[audiencesv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(&audiencesv1.DeleteResponse{}), nil
}

func (s *Server) Preview(ctx context.Context, req *connect.Request[audiencesv1.PreviewRequest]) (*connect.Response[audiencesv1.PreviewResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	projectID := principal.Project.ID
	rules := req.Msg.GetRuleSet()
	if id := req.Msg.GetAudienceId(); id != "" {
		audience, err := s.service.Get(ctx, projectID, id)
		if err != nil {
			return nil, audienceError(ctx, err)
		}
		rules = audience.GetRuleSet()
	}
	now := time.Now()
	preview, err := s.service.Preview(ctx, projectID, rules, now)
	if err != nil {
		return nil, audienceError(ctx, err)
	}
	return connect.NewResponse(audiencesv1.PreviewResponse_builder{
		Count:          proto.Uint64(preview.Count),
		ProfileIds:     preview.ProfileIDs,
		EvaluationTime: timestamppb.New(now),
	}.Build()), nil
}

func audienceError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, coreaudiences.ErrNotFound):
		return apperr.NotFound(apperr.ReasonAudienceNotFound, "audience not found")
	case errors.Is(err, coreaudiences.ErrChanged):
		return apperr.FailedPrecondition(apperr.ReasonAudienceChanged, "the audience was edited since you read it")
	case errors.Is(err, coreaudiences.ErrInvalidRules),
		errors.Is(err, coreaudiences.ErrInvalidName),
		errors.Is(err, coreaudiences.ErrInvalidPage):
		return apperr.Invalid(apperr.ReasonInvalidAudience, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		slog.ErrorContext(ctx, "audience operation failed", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
