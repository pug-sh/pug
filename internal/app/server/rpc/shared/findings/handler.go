// Package findings serves shared.findings.v1: what moved when an event count did, and how a week
// went. /mcp exposes them as explain_change and summarize_week.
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
	"github.com/pug-sh/pug/internal/core/weeksummary"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
)

// explainer is *corefindings.Service, but in tests.
type explainer interface {
	Explain(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time) (*findingsv1.Finding, error)
}

// summarizer is *weeksummary.Service, but in tests.
type summarizer interface {
	Summarize(ctx context.Context, p weeksummary.Project, date, now time.Time) (*findingsv1.WeekSummary, error)
}

type server struct {
	service explainer
	weeks   summarizer
	findingsv1connect.UnimplementedFindingsServiceHandler
}

// NewServer creates the FindingsService handler.
func NewServer(service *corefindings.Service, weeks *weeksummary.Service) *server {
	return &server{service: service, weeks: weeks}
}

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

// SummarizeWeek answers about a week in the project's own time zone.
func (s *server) SummarizeWeek(
	ctx context.Context,
	req *connect.Request[findingsv1.SummarizeWeekRequest],
) (*connect.Response[findingsv1.SummarizeWeekResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	var date time.Time
	if d := req.Msg.GetDate(); d != "" {
		if date, err = time.Parse(time.DateOnly, d); err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, "That isn't a date. Use YYYY-MM-DD.")
		}
	}
	p := principal.Project
	summary, err := s.weeks.Summarize(ctx, weeksummary.Project{
		ID: p.ID, CreateTime: p.CreateTime.Time, Timezone: p.ReportingTimezone,
	}, date, time.Now())
	if err != nil {
		return nil, summarizeError(err)
	}
	return connect.NewResponse(findingsv1.SummarizeWeekResponse_builder{Summary: summary}.Build()), nil
}

func summarizeError(err error) error {
	if errors.Is(err, weeksummary.ErrNotOver) {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, "That week isn't over yet. Leave date out for the last whole week.")
	}
	if errors.Is(err, coreinsights.ErrTooManyRows) {
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonFindingTooLarge,
			"That week has too many events to compare. Explain a single day of it instead.")
	}
	return rpc.InsightErr(err)
}
