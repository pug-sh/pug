package findings

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type fakeExplainer struct {
	err                 error
	projectID, timezone string
}

func (f *fakeExplainer) Explain(_ context.Context, projectID, timezone string, _ *findingsv1.ExplainRequest, _ time.Time) (*findingsv1.Finding, error) {
	f.projectID, f.timezone = projectID, timezone
	if f.err != nil {
		return nil, f.err
	}
	return findingsv1.Finding_builder{TimeZone: &timezone}.Build(), nil
}

func inProject(t *testing.T) context.Context {
	t.Helper()
	return authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "proj", ReportingTimezone: "Asia/Kolkata"}})
}

func request(spec insightsv1.InsightQuerySpec_builder, series *findingsv1.Series) *connect.Request[findingsv1.ExplainRequest] {
	return connect.NewRequest(findingsv1.ExplainRequest_builder{Spec: spec.Build(), Series: series}.Build())
}

func signUps(filters ...*commonv1.PropertyFilter) []*insightsv1.EventQuery {
	return []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
		Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up"), Filters: filters}.Build(),
	}.Build()}
}

// A spec over the size limit is refused before it is explained.
func TestExplain_RefusesASpecOverTheSizeLimit(t *testing.T) {
	f := &fakeExplainer{}
	_, err := (&server{service: f}).Explain(inProject(t), connect.NewRequest(findingsv1.ExplainRequest_builder{Spec: insightstest.OverMaxSize()}.Build()))
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code() != connect.CodeInvalidArgument || ae.Reason() != apperr.ReasonInvalidInsightQuery {
		t.Errorf("err = %v, want InvalidArgument %s", err, apperr.ReasonInvalidInsightQuery)
	}
	if f.projectID != "" {
		t.Error("the spec reached the service")
	}
}

func TestExplain_UsesTheProjectsZone(t *testing.T) {
	f := &fakeExplainer{}
	resp, err := (&server{service: f}).Explain(inProject(t), request(insightsv1.InsightQuerySpec_builder{Events: signUps()}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if f.projectID != "proj" || f.timezone != "Asia/Kolkata" || resp.Msg.GetFinding().GetTimeZone() != "Asia/Kolkata" {
		t.Errorf("explained %s in %s, and answered %v", f.projectID, f.timezone, resp.Msg)
	}
}

// The way out of a count that would read too much depends on what made it read events at all.
func TestExplain_TooLarge(t *testing.T) {
	india := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
	}.Build()
	series := findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("iOS")}.Build()
	onEvent := insightsv1.InsightQuerySpec_builder{Events: signUps(india)}
	onChart := insightsv1.InsightQuerySpec_builder{
		Events:       signUps(),
		FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{india}}.Build()},
	}
	const (
		filters = "Too many events to compare here. Pick a shorter span, or remove the filters to compare every event."
		both    = "Too many events to compare here. Pick a shorter span, or explain the whole chart without its filters."
	)
	for name, tc := range map[string]struct {
		req  *connect.Request[findingsv1.ExplainRequest]
		want string
	}{
		"a filter on the event":  {request(onEvent, nil), filters},
		"a filter on the chart":  {request(onChart, nil), filters},
		"a series":               {request(insightsv1.InsightQuerySpec_builder{Events: signUps()}, series), "Too many events to compare here. Pick a shorter span, or explain the whole chart instead of one series."},
		"a series and a filter":  {request(onEvent, series), both},
		"a series of a filtered": {request(onChart, series), both},
		"neither":                {request(insightsv1.InsightQuerySpec_builder{Events: signUps()}, nil), "Too many events to compare here. Pick a shorter span."},
	} {
		t.Run(name, func(t *testing.T) {
			s := &server{service: &fakeExplainer{err: fmt.Errorf("explain: %w", coreinsights.ErrTooManyRows)}}
			_, err := s.Explain(inProject(t), tc.req)
			wantError(t, err, connect.CodeResourceExhausted, apperr.ReasonFindingTooLarge, tc.want)
		})
	}
}

func TestExplain_Errors(t *testing.T) {
	badFilter := &coreinsights.Executor{}
	_, invalid := badFilter.CountWindows(t.Context(), "proj", insightsv1.QueryRequest_builder{Spec: insightsv1.InsightQuerySpec_builder{
		Events: signUps(commonv1.PropertyFilter_builder{
			Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("lots"),
		}.Build()),
	}.Build()}.Build(), nil, []coreinsights.TimeWindow{{}}, time.Now())
	if invalid == nil {
		t.Fatal("a filter for more than \"lots\" was let through")
	}
	_, _, overLimit := coreinsights.NewExecutor(insightstest.OverMemory{}).NewestEvent(t.Context(), "proj", time.Now())
	for name, tc := range map[string]struct {
		err    error
		code   connect.Code
		reason apperr.Reason
		want   string
	}{
		// True of a span that began seconds ago, and of one that starts tomorrow.
		"too early": {corefindings.ErrTooEarly, connect.CodeInvalidArgument, apperr.ReasonInvalidInsightQuery,
			"That span hasn't run for a minute yet. Pick an earlier one."},
		"a filter its builder refuses": {fmt.Errorf("explain: %w", invalid), connect.CodeInvalidArgument, apperr.ReasonInvalidInsightQuery,
			"invalid query parameters: " + invalid.Error()},
		"a note with nothing to compare": {&corefindings.NoteError{Message: "Ask again tomorrow."}, connect.CodeInvalidArgument,
			apperr.ReasonInvalidInsightQuery, "Ask again tomorrow."},
		"a note that isn't there": {fmt.Errorf("explain: %w", coreannotations.ErrNotFound), connect.CodeNotFound,
			apperr.ReasonAnnotationNotFound, "annotation not found"},
		"a query with no turn": {&coreinsights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_TOO_MANY_QUERIES, Message: "Wait."},
			connect.CodeResourceExhausted, "TOO_MANY_QUERIES", "Wait."},
		"a query at its limit": {fmt.Errorf("explain: %w", overLimit), connect.CodeResourceExhausted, "QUERY_TOO_MUCH_MEMORY", insightstest.TooMuchMemory},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&server{service: &fakeExplainer{err: tc.err}}).Explain(inProject(t), request(insightsv1.InsightQuerySpec_builder{Events: signUps()}, nil))
			wantError(t, err, tc.code, tc.reason, tc.want)
		})
	}
	t.Run("anything else says nothing of itself", func(t *testing.T) {
		_, err := (&server{service: &fakeExplainer{err: errors.New("dial tcp 10.0.0.1:9000")}}).Explain(inProject(t), request(insightsv1.InsightQuerySpec_builder{Events: signUps()}, nil))
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != connect.CodeInternal || ce.Message() != "internal error" {
			t.Errorf("err = %v, want a bare internal error", err)
		}
	})
}

func wantError(t *testing.T, err error, code connect.Code, reason apperr.Reason, message string) {
	t.Helper()
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v (%T), want an application error", err, err)
	}
	if ae.Code() != code || ae.Reason() != reason || ae.Message() != message {
		t.Errorf("got %v, %s, %q\nwant %v, %s, %q", ae.Code(), ae.Reason(), ae.Message(), code, reason, message)
	}
}

func TestExplain_Unauthenticated(t *testing.T) {
	_, err := (&server{}).Explain(context.Background(), connect.NewRequest(&findingsv1.ExplainRequest{}))
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestExplain_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (&server{}).Explain(ctx, connect.NewRequest(&findingsv1.ExplainRequest{})); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("err = %v, want CodeCanceled", err)
	}
}
