// Package endpoints serves dashboard.endpoints.v1, where a project's events come in besides pug's own address.
package endpoints

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/endpoints/v1"
)

// passesLast is how long after its last run the job still counts as one that runs, every five minutes when it does.
const passesLast = time.Hour

type Server struct {
	service  *coreendpoints.Service
	lastPass func(context.Context) (time.Time, error)
}

// NewServer serves a project's endpoints. lastPass says when the job that calls them began its last run that worked, which is
// zero when none has.
func NewServer(service *coreendpoints.Service, lastPass func(context.Context) (time.Time, error)) *Server {
	return &Server{service: service, lastPass: lastPass}
}

func (s *Server) List(ctx context.Context, _ *connect.Request[endpointsv1.ListRequest]) (*connect.Response[endpointsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	list, unlisted, err := s.service.List(ctx, principal.Project.ID)
	if err != nil {
		return nil, endpointError(err)
	}
	passed, err := s.lastPass(ctx)
	if err != nil {
		return nil, endpointError(err)
	}
	now := time.Now()
	answer := make([]*endpointsv1.Endpoint, len(list))
	for i, e := range list {
		answer[i] = encode(e, now)
	}
	return connect.NewResponse(endpointsv1.ListResponse_builder{
		Endpoints: answer, UnlistedProxy: proto.Bool(unlisted), RegularChecks: proto.Bool(now.Sub(passed) < passesLast),
		NamesEnabled: proto.Bool(s.service.RunsNames()),
	}.Build()), nil
}

func (s *Server) Create(ctx context.Context, req *connect.Request[endpointsv1.CreateRequest]) (*connect.Response[endpointsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	var created coreendpoints.Endpoint
	if req.Msg.GetKind() == endpointsv1.EndpointKind_ENDPOINT_KIND_NAME {
		created, err = s.service.CreateName(ctx, principal.Project, caller.Customer.ID, req.Msg.GetAddress())
	} else {
		created, err = s.service.Create(ctx, principal.Project.ID, caller.Customer.ID, req.Msg.GetAddress())
	}
	if err != nil {
		return nil, endpointError(err)
	}
	return connect.NewResponse(endpointsv1.CreateResponse_builder{Endpoint: encode(created, time.Now())}.Build()), nil
}

func (s *Server) Check(ctx context.Context, req *connect.Request[endpointsv1.CheckRequest]) (*connect.Response[endpointsv1.CheckResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}
	checked, err := s.service.Check(ctx, principal.Project.ID, caller.Customer.ID, req.Msg.GetId())
	if err != nil {
		return nil, endpointError(err)
	}
	return connect.NewResponse(endpointsv1.CheckResponse_builder{Endpoint: encode(checked, time.Now())}.Build()), nil
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[endpointsv1.DeleteRequest]) (*connect.Response[endpointsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		return nil, endpointError(err)
	}
	return connect.NewResponse(&endpointsv1.DeleteResponse{}), nil
}

var states = map[coreendpoints.State]endpointsv1.EndpointState{
	coreendpoints.Waiting:  endpointsv1.EndpointState_ENDPOINT_STATE_WAITING,
	coreendpoints.Ready:    endpointsv1.EndpointState_ENDPOINT_STATE_READY,
	coreendpoints.Working:  endpointsv1.EndpointState_ENDPOINT_STATE_WORKING,
	coreendpoints.Quiet:    endpointsv1.EndpointState_ENDPOINT_STATE_QUIET,
	coreendpoints.Broken:   endpointsv1.EndpointState_ENDPOINT_STATE_BROKEN,
	coreendpoints.Securing: endpointsv1.EndpointState_ENDPOINT_STATE_SECURING,
}

var problems = map[coreendpoints.Problem]endpointsv1.EndpointProblem{
	coreendpoints.ProblemUnreachable: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_UNREACHABLE,
	coreendpoints.ProblemRefused:     endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_REFUSED,
	coreendpoints.ProblemOtherAnswer: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_OTHER_ANSWER,
	coreendpoints.ProblemOtherPug:    endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_OTHER_PUG,
	coreendpoints.ProblemNoVisitor:   endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_NO_VISITOR,
	coreendpoints.ProblemNoRecord:    endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_NO_RECORD,
	coreendpoints.ProblemOtherTarget: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_OTHER_TARGET,
	coreendpoints.ProblemProxied:     endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_PROXIED,
	coreendpoints.ProblemCertificate: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_CERTIFICATE,
	coreendpoints.ProblemCAA:         endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_CAA,
	coreendpoints.ProblemNameRefused: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_NAME_REFUSED,
	coreendpoints.ProblemInternal:    endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_INTERNAL,
}

func encode(e coreendpoints.Endpoint, now time.Time) *endpointsv1.Endpoint {
	answer := endpointsv1.Endpoint_builder{
		Id:          proto.String(e.ID),
		Address:     proto.String(e.Address),
		Kind:        endpointsv1.EndpointKind_ENDPOINT_KIND_PROXY.Enum(),
		State:       states[e.State(now)].Enum(),
		ProblemTime: timeOrNone(e.ProblemTime),
		EventTime:   timeOrNone(e.EventTime),
		CreateTime:  timeOrNone(e.CreateTime),
	}
	if e.Target != "" {
		answer.Kind, answer.Target = endpointsv1.EndpointKind_ENDPOINT_KIND_NAME.Enum(), proto.String(e.Target)
	}
	if e.FoundTarget != "" {
		answer.FoundTarget = proto.String(e.FoundTarget)
	}
	if e.Problem != "" {
		answer.Problem = problems[e.Problem].Enum()
	}
	if e.Proxy != "" {
		answer.Proxy = proto.String(e.Proxy)
	}
	return answer.Build()
}

func timeOrNone(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// endpointError translates a service error for the page. The service logged and recorded any failure where it met it.
func endpointError(err error) error {
	switch {
	case errors.Is(err, coreendpoints.ErrAddress):
		return apperr.Invalid(apperr.ReasonEndpointAddressInvalid,
			"Enter the address where the proxy runs, with its path, such as www.example.com/data. It has to answer over https.")
	case errors.Is(err, coreendpoints.ErrName):
		return apperr.Invalid(apperr.ReasonEndpointAddressInvalid,
			"Enter a name below your domain, without a path, such as data.example.com. It can't be one where your site is, such as www.example.com.")
	case errors.Is(err, coreendpoints.ErrNoNames):
		return apperr.Invalid(apperr.ReasonEndpointAddressInvalid,
			"This server runs no names on your domain. Enter the address of a proxy instead, such as www.example.com/data.")
	case errors.Is(err, coreendpoints.ErrNotFound):
		return apperr.NotFound(apperr.ReasonEndpointNotFound, "This project has no such endpoint.")
	case errors.Is(err, coreendpoints.ErrTaken):
		return apperr.AlreadyExists(apperr.ReasonEndpointTaken, "This project already has an endpoint at this address.")
	case errors.Is(err, coreendpoints.ErrLimit):
		return apperr.FailedPrecondition(apperr.ReasonEndpointLimitReached, fmt.Sprintf(
			"This project already has %d proxies, the most it can have. Delete one to make room.", coreendpoints.MaxPerProject))
	case errors.Is(err, coreendpoints.ErrNameLimit):
		return apperr.FailedPrecondition(apperr.ReasonEndpointLimitReached, fmt.Sprintf(
			"Your organization already has %d names, the most it can have. Delete one to make room.", coreendpoints.MaxNames))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
