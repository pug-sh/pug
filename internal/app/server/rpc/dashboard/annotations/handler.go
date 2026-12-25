// Package annotations serves the dashboard's project-scoped chart notes.
package annotations

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// comparer is *corefindings.Service, but in tests.
type comparer interface {
	Compare(ctx context.Context, projectID, timezone string, req *annotationsv1.CompareRequest, now time.Time) (*annotationsv1.CompareResponse, error)
}

type Server struct {
	service  *coreannotations.Service
	findings comparer
}

func NewServer(service *coreannotations.Service, findings *corefindings.Service) *Server {
	return &Server{service: service, findings: findings}
}

func (s *Server) List(ctx context.Context, req *connect.Request[annotationsv1.ListRequest]) (*connect.Response[annotationsv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	notes, next, err := s.service.List(ctx, principal.Project.ID, req.Msg.GetStartTime().AsTime(), req.Msg.GetEndTime().AsTime(),
		req.Msg.GetPageSize(), req.Msg.GetPageToken())
	if err != nil {
		return nil, annotationError(err)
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
	if err := checkChartQuery(req.Msg); err != nil {
		return nil, err
	}
	note, err := s.service.Create(ctx, principal.Project.ID, caller.Customer.ID, personNote(req.Msg))
	if err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(annotationsv1.CreateResponse_builder{Annotation: note}.Build()), nil
}

func (s *Server) Update(ctx context.Context, req *connect.Request[annotationsv1.UpdateRequest]) (*connect.Response[annotationsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkChartQuery(req.Msg); err != nil {
		return nil, err
	}
	note, err := s.service.Update(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetEtag(), personNote(req.Msg), replaced(req.Msg))
	if err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(annotationsv1.UpdateResponse_builder{Annotation: note}.Build()), nil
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
	GetChartQuery() *insightsv1.InsightQuerySpec
}

// checkChartQuery refuses a chart query larger than an insight query may be.
func checkChartQuery(r noteRequest) error {
	if coreinsights.CheckSpecSize(r.GetChartQuery()) != nil {
		return apperr.Invalid(apperr.ReasonAnnotationChartQueryInvalid,
			"the note's chart query is larger than 256 KiB; use fewer events, filters or values, or save the note without it")
	}
	return nil
}

func personNote(r noteRequest) coreannotations.PersonNote {
	n := coreannotations.PersonNote{
		Text:       r.GetText(),
		Start:      r.GetStartTime().AsTime(),
		Ongoing:    r.GetOngoing(),
		Emoji:      r.GetEmoji(),
		Category:   r.GetCategory(),
		URI:        r.GetUri(),
		ChartQuery: r.GetChartQuery(),
	}
	// An unset end_time would read as 1970, not as no end.
	if r.HasEndTime() {
		n.End = r.GetEndTime().AsTime()
	}
	return n
}

// replaced names the fields an Update replaces, as AIP-134 has it: with no
// update_mask, the ones the request sets; with one, the ones it names, and
// all of them for "*". Validation has refused any other path.
func replaced(r *annotationsv1.UpdateRequest) coreannotations.Fields {
	if !r.HasUpdateMask() {
		return coreannotations.Fields{
			Text: r.HasText(), Start: r.HasStartTime(), End: r.HasEndTime(), Ongoing: r.HasOngoing(),
			Emoji: r.HasEmoji(), Category: r.HasCategory(), URI: r.HasUri(), ChartQuery: r.HasChartQuery(),
		}
	}
	var f coreannotations.Fields
	for _, path := range r.GetUpdateMask().GetPaths() {
		switch path {
		case "*":
			return coreannotations.Fields{
				Text: true, Start: true, End: true, Ongoing: true, Emoji: true, Category: true, URI: true, ChartQuery: true,
			}
		case "text":
			f.Text = true
		case "start_time":
			f.Start = true
		case "end_time":
			f.End = true
		case "ongoing":
			f.Ongoing = true
		case "emoji":
			f.Emoji = true
		case "category":
			f.Category = true
		case "uri":
			f.URI = true
		case "chart_query":
			f.ChartQuery = true
		}
	}
	return f
}

func (s *Server) Delete(ctx context.Context, req *connect.Request[annotationsv1.DeleteRequest]) (*connect.Response[annotationsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.service.Delete(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetEtag()); err != nil {
		return nil, annotationError(err)
	}
	return connect.NewResponse(&annotationsv1.DeleteResponse{}), nil
}

// Compare answers in the project's own time zone, as its charts are drawn.
func (s *Server) Compare(ctx context.Context, req *connect.Request[annotationsv1.CompareRequest]) (*connect.Response[annotationsv1.CompareResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := coreinsights.CheckSpecSize(req.Msg.GetChartQuery()); err != nil {
		return nil, rpc.InsightErr(err)
	}
	resp, err := s.findings.Compare(ctx, principal.Project.ID, principal.Project.ReportingTimezone, req.Msg, time.Now())
	if errors.Is(err, coreannotations.ErrNotFound) {
		return nil, annotationError(err)
	}
	if err != nil {
		return nil, rpc.InsightErr(err)
	}
	return connect.NewResponse(resp), nil
}

// annotationError translates a service error. The service logged and recorded
// any failure where it met it, so this has no context to record on.
func annotationError(err error) error {
	switch {
	case errors.Is(err, coreannotations.ErrNotFound):
		return apperr.NotFound(apperr.ReasonAnnotationNotFound, "annotation not found")
	case errors.Is(err, coreannotations.ErrNotEditable):
		return apperr.FailedPrecondition(apperr.ReasonAnnotationNotEditable, "a note pug wrote can be dismissed but not edited")
	case errors.Is(err, coreannotations.ErrUnsupportedEmoji):
		return apperr.Invalid(apperr.ReasonAnnotationEmojiUnsupported, "the emoji isn't one the dashboard can draw")
	case errors.Is(err, coreannotations.ErrChanged):
		return apperr.Aborted(apperr.ReasonAnnotationChanged, "the note changed since you read it; read it again")
	case errors.Is(err, coreannotations.ErrInvalidRange):
		return apperr.Invalid(apperr.ReasonAnnotationRangeInvalid,
			"the note's range is invalid: its end must be 1 minute to 400 days after its start, and an ongoing note has no end")
	case errors.Is(err, coreannotations.ErrInvalidChartQuery):
		return apperr.Invalid(apperr.ReasonAnnotationChartQueryInvalid,
			"the note's chart query holds a NUL character, which can't be stored; save the note without it")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
