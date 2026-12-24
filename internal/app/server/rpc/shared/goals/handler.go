// Package goals serves shared.goals.v1, a project's goals for the app and for the assistants connected to it.
package goals

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	goalsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1"
)

// countTimeout is how long List waits for its goals' counts before it answers without them.
const countTimeout = 10 * time.Second

type Server struct{ service *coregoals.Service }

func NewServer(service *coregoals.Service) *Server { return &Server{service: service} }

func (s *Server) List(ctx context.Context, req *connect.Request[goalsv1.ListRequest]) (*connect.Response[goalsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.service.List(ctx, principal.Project.ID)
	if err != nil {
		return nil, goalError(err, "")
	}
	goals, events := make([]*goalsv1.Goal, len(set)), make([]*commonv1.EventFilter, len(set))
	for i, g := range set {
		goals[i], events[i] = goalToRPC(g), g.Event
	}
	if req.Msg.GetView() != goalsv1.GoalView_GOAL_VIEW_BASIC {
		ctx, cancel := context.WithTimeout(ctx, countTimeout)
		defer cancel()
		// Goals can be read and changed without their numbers. The service logged why there are none.
		if counts, err := s.service.Count(ctx, principal.Project.ID, events, time.Now()); err == nil {
			for i, c := range counts {
				goals[i].SetCounts(countsToRPC(c))
			}
		}
	}
	return connect.NewResponse(goalsv1.ListResponse_builder{Goals: goals}.Build()), nil
}

func (s *Server) Suggest(ctx context.Context, _ *connect.Request[goalsv1.SuggestRequest]) (*connect.Response[goalsv1.SuggestResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	found, err := s.service.Suggest(ctx, principal.Project.ID, time.Now())
	if err != nil {
		return nil, goalError(err, "")
	}
	suggestions := make([]*goalsv1.GoalSuggestion, len(found))
	for i, f := range found {
		suggestions[i] = goalsv1.GoalSuggestion_builder{
			DisplayName:   proto.String(f.DisplayName),
			Event:         f.Event,
			Counts:        countsToRPC(f.Counts),
			LooksLikeGoal: proto.Bool(f.LooksLikeGoal),
		}.Build()
	}
	return connect.NewResponse(goalsv1.SuggestResponse_builder{Suggestions: suggestions}.Build()), nil
}

func (s *Server) Preview(ctx context.Context, req *connect.Request[goalsv1.PreviewRequest]) (*connect.Response[goalsv1.PreviewResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := s.service.Preview(ctx, principal.Project.ID, req.Msg.GetEvent(), time.Now())
	if err != nil {
		return nil, goalError(err, "")
	}
	return connect.NewResponse(goalsv1.PreviewResponse_builder{Counts: countsToRPC(counts)}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[goalsv1.CreateRequest]) (*connect.Response[goalsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	goal, err := s.service.Create(ctx, principal.Project.ID, req.Msg.GetDisplayName(), req.Msg.GetEvent())
	if err != nil {
		return nil, goalError(err, req.Msg.GetDisplayName())
	}
	return connect.NewResponse(goalsv1.CreateResponse_builder{Goal: goalToRPC(goal)}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[goalsv1.UpdateRequest]) (*connect.Response[goalsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	goal, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), version(req.Msg.GetEtag()), req.Msg.GetDisplayName(), req.Msg.GetEvent())
	if err != nil {
		return nil, goalError(err, req.Msg.GetDisplayName())
	}
	return connect.NewResponse(goalsv1.UpdateResponse_builder{Goal: goalToRPC(goal)}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[goalsv1.DeleteRequest]) (*connect.Response[goalsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId(), version(req.Msg.GetEtag())); err != nil {
		return nil, goalError(err, "")
	}
	return connect.NewResponse(&goalsv1.DeleteResponse{}), nil
}

// version is the write an etag names. Validation holds one to at most 18 digits, so it always parses.
func version(etag string) int64 {
	v, _ := strconv.ParseInt(etag, 10, 64)
	return v
}

func goalToRPC(g coregoals.Goal) *goalsv1.Goal {
	return goalsv1.Goal_builder{
		Id:          proto.String(g.ID),
		DisplayName: proto.String(g.DisplayName),
		Event:       g.Event,
		Etag:        proto.String(strconv.FormatInt(g.Version, 10)),
	}.Build()
}

func countsToRPC(c coregoals.Counts) *goalsv1.GoalCounts {
	return goalsv1.GoalCounts_builder{
		VisitorCount:              proto.Int64(c.Visitors),
		AfterArrivingVisitorCount: proto.Int64(c.AfterArriving),
	}.Build()
}

// goalError translates a service error into words for an assistant, which decides from them what to do next. name is the
// one that the request gives the goal. The service logged and recorded any failure where it met it, so this has no
// context to record on.
func goalError(err error, name string) error {
	if invalid, ok := errors.AsType[*coregoals.InvalidEventError](err); ok {
		return apperr.Invalid(apperr.ReasonGoalEventInvalid, invalid.Message)
	}
	switch {
	case errors.Is(err, coregoals.ErrNotFound):
		return apperr.NotFound(apperr.ReasonGoalNotFound, "This project has no such goal. Call list_goals for the current ones.")
	case errors.Is(err, coregoals.ErrChanged):
		return apperr.Aborted(apperr.ReasonGoalChanged,
			"The goal changed since you read it. Read it again with list_goals, then send its new etag.")
	case errors.Is(err, coregoals.ErrLimit):
		return apperr.FailedPrecondition(apperr.ReasonGoalLimitReached, fmt.Sprintf(
			"This project already has %d goals, the most it can have. Ask the person which one to replace, then change it with update_goal.",
			coregoals.MaxPerProject))
	case errors.Is(err, coregoals.ErrNameTaken):
		return apperr.AlreadyExists(apperr.ReasonGoalNameTaken, fmt.Sprintf(
			"This project already has a goal named %q. If an earlier call of yours got no answer, it may have saved this goal: check with list_goals.",
			strings.TrimSpace(name)))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return rpc.InsightErr(err)
	}
}
