// Package findings serves shared.findings.v1: what moved when an event count did. /mcp exposes
// it as explain_change.
package findings

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
)

// explainer is *corefindings.Service, but in tests.
type explainer interface {
	Explain(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time) (*findingsv1.Finding, error)
}

type server struct {
	service explainer
	findingsv1connect.UnimplementedFindingsServiceHandler
}

// NewServer creates the FindingsService handler.
func NewServer(service *corefindings.Service) *server { return &server{service: service} }

// Explain answers in the project's own time zone, as its charts are drawn.
func (s *server) Explain(
	ctx context.Context,
	req *connect.Request[findingsv1.ExplainRequest],
) (*connect.Response[findingsv1.ExplainResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := coreinsights.CheckSpecSize(req.Msg.GetSpec()); err != nil {
		return nil, explainError(req.Msg, err)
	}
	finding, err := s.service.Explain(ctx, principal.Project.ID, principal.Project.ReportingTimezone, req.Msg, time.Now())
	if err != nil {
		return nil, explainError(req.Msg, err)
	}
	return connect.NewResponse(findingsv1.ExplainResponse_builder{Finding: finding}.Build()), nil
}

func explainError(req *findingsv1.ExplainRequest, err error) error {
	if errors.Is(err, corefindings.ErrTooEarly) {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, "That span hasn't run for a minute yet. Pick an earlier one.")
	}
	if note, ok := errors.AsType[*corefindings.NoteError](err); ok {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, note.Message)
	}
	if errors.Is(err, coreannotations.ErrNotFound) {
		return apperr.NotFound(apperr.ReasonAnnotationNotFound, "annotation not found")
	}
	if errors.Is(err, coreinsights.ErrTooManyRows) {
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonFindingTooLarge, "Too many events to compare here. Pick a shorter span"+otherWayOut(req))
	}
	return rpc.InsightErr(err)
}

// otherWayOut ends the advice on a count that would read too much with what else makes it read
// events one by one, where a rollup could have counted them: a filter, or a single series. It has
// nothing to offer a project in a zone off the half-hour grid, or a server without the rollup.
func otherWayOut(req *findingsv1.ExplainRequest) string {
	filtered := len(req.GetSpec().GetFilterGroups()) > 0
	for _, e := range req.GetSpec().GetEvents() {
		filtered = filtered || len(e.GetEvent().GetFilters()) > 0
	}
	switch {
	case filtered && req.HasSeries():
		return ", or explain the whole chart without its filters."
	case filtered:
		return ", or remove the filters to compare every event."
	case req.HasSeries():
		return ", or explain the whole chart instead of one series."
	default:
		return "."
	}
}
