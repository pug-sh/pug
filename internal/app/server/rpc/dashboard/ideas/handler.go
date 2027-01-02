// Package ideas serves dashboard.ideas.v1, a project's ideas for the app.
package ideas

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	// testTimeout is how long Test and StartTry have. The app waits a minute, and what was found by then is still stored.
	testTimeout = 55 * time.Second
	// searchingFor is how long after its last search the job still counts as one that searches. It does so every hour.
	searchingFor = 48 * time.Hour
)

type Server struct {
	service  *coreideas.Service
	journeys *coreideas.Journeys
	lastRun  func(context.Context, cron.Task) (time.Time, error)
}

// NewServer serves ideas. lastRun says when the nightly job began its last run in which a task of its worked, which is zero when
// none has.
func NewServer(service *coreideas.Service, journeys *coreideas.Journeys, lastRun func(context.Context, cron.Task) (time.Time, error)) *Server {
	return &Server{service: service, journeys: journeys, lastRun: lastRun}
}

func (s *Server) List(ctx context.Context, _ *connect.Request[ideasv1.ListRequest]) (*connect.Response[ideasv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	ideas, err := s.service.List(ctx, principal.Project.ID)
	if err != nil {
		return nil, ideaError(err)
	}
	tested, err := s.lastRun(ctx, cron.TaskTestIdeas)
	if err != nil {
		return nil, ideaError(err)
	}
	resp := ideasv1.ListResponse_builder{Ideas: ideas, SupportsTries: new(true)}.Build()
	if !tested.IsZero() {
		resp.SetNightlyTestTime(timestamppb.New(tested))
	}
	return connect.NewResponse(resp), nil
}

func (s *Server) ListSearches(ctx context.Context, _ *connect.Request[ideasv1.ListSearchesRequest]) (*connect.Response[ideasv1.ListSearchesResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	searches, err := s.service.Searches(ctx, principal.Project.ID)
	if err != nil {
		return nil, ideaError(err)
	}
	searched, err := s.lastRun(ctx, cron.TaskSearchIdeas)
	if err != nil {
		return nil, ideaError(err)
	}
	searching := time.Since(searched) < searchingFor
	return connect.NewResponse(ideasv1.ListSearchesResponse_builder{Searches: searches, Searching: &searching}.Build()), nil
}

func (s *Server) Get(ctx context.Context, req *connect.Request[ideasv1.GetRequest]) (*connect.Response[ideasv1.GetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	idea, err := s.service.Get(ctx, principal.Project.ID, req.Msg.GetId())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.GetResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[ideasv1.CreateRequest]) (*connect.Response[ideasv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	idea, err := s.service.Create(ctx, principal.Project.ID, caller.Customer.ID, req.Msg.GetEvent(), req.Msg.GetOutcome())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.CreateResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[ideasv1.UpdateRequest]) (*connect.Response[ideasv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	idea, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetDisplayName())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.UpdateResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[ideasv1.DeleteRequest]) (*connect.Response[ideasv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(&ideasv1.DeleteResponse{}), nil
}

func (s *Server) Test(ctx context.Context, req *connect.Request[ideasv1.TestRequest]) (*connect.Response[ideasv1.TestResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	idea, err := s.service.Test(ctx, principal.Project.ID, principal.Project.ReportingTimezone, req.Msg.GetId(), time.Now())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.TestResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) StartTry(ctx context.Context, req *connect.Request[ideasv1.StartTryRequest]) (*connect.Response[ideasv1.StartTryResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	idea, err := s.service.StartTry(ctx, principal.Project.ID, principal.Project.ReportingTimezone, caller.Customer.ID,
		req.Msg.GetId(), req.Msg.GetReplacedTryId(), time.Now())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.StartTryResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) StopTry(ctx context.Context, req *connect.Request[ideasv1.StopTryRequest]) (*connect.Response[ideasv1.StopTryResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	idea, err := s.service.StopTry(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetTryId(), time.Now())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.StopTryResponse_builder{Idea: idea}.Build()), nil
}

func (s *Server) ListJourneys(ctx context.Context, req *connect.Request[ideasv1.ListJourneysRequest]) (*connect.Response[ideasv1.ListJourneysResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	journeys, next, err := s.journeys.List(ctx, principal.Project.ID, principal.Project.ReportingTimezone,
		req.Msg.GetOutcome(), int(req.Msg.GetPageSize()), req.Msg.GetPageToken(), time.Now())
	if err != nil {
		return nil, ideaError(err)
	}
	return connect.NewResponse(ideasv1.ListJourneysResponse_builder{Journeys: journeys, NextPageToken: &next}.Build()), nil
}

// ideaError translates a service error into words for the page, which shows them. The service logged and recorded any
// failure where it met it.
func ideaError(err error) error {
	if invalid, ok := errors.AsType[*coreideas.InvalidEventError](err); ok {
		return apperr.Invalid(apperr.ReasonIdeaEventInvalid, invalid.Message)
	}
	switch {
	case errors.Is(err, coreideas.ErrNotFound):
		return apperr.NotFound(apperr.ReasonIdeaNotFound, "This project has no such idea.")
	case errors.Is(err, coreideas.ErrTryRunning):
		return apperr.Aborted(apperr.ReasonIdeaTryRunning, "This project is already trying another idea for this outcome. Load the page again to see it.")
	case errors.Is(err, coreideas.ErrLimit):
		return apperr.FailedPrecondition(apperr.ReasonIdeaLimitReached, fmt.Sprintf(
			"This project already has %d ideas, the most it can have. Delete one to make room.", coreideas.MaxPerProject))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return rpc.InsightErr(err)
	}
}
