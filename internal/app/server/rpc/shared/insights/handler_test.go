package insights

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/guide"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// noClickHouse is a service that can refuse a query but not run one.
func noClickHouse() *coreinsights.Service {
	return coreinsights.NewService(&coreinsights.Executor{}, redis.NewClient(&redis.Options{}))
}

// Whoever asked for too much hears what to change, and not that the server failed.
func TestAQueryAtItsLimitSaysSo(t *testing.T) {
	executor := coreinsights.NewExecutor(insightstest.OverMemory{})
	s := NewServer(coreinsights.NewService(executor, insightstest.NoRedis()), executor, "")
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "proj"}})
	now := time.Now()
	lastDay := commonv1.TimeRange_builder{From: timestamppb.New(now.AddDate(0, 0, -1)), To: timestamppb.New(now)}.Build()
	for name, ask := range map[string]func() error{
		"Query": func() error {
			_, err := s.Query(ctx, connect.NewRequest(insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("view")}.Build()}.Build()},
				}.Build(),
				TimeRange: lastDay, Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
			}.Build()))
			return err
		},
		"SegmentUsers": func() error {
			_, err := s.SegmentUsers(ctx, connect.NewRequest(insightsv1.SegmentUsersRequest_builder{TimeRange: lastDay}.Build()))
			return err
		},
		"GetFilterSchema": func() error {
			_, err := s.GetFilterSchema(ctx, connect.NewRequest(&commonv1.GetFilterSchemaRequest{}))
			return err
		},
		"GetPropertyValues": func() error {
			_, err := s.GetPropertyValues(ctx, connect.NewRequest(insightsv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String("plan"), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
			}.Build()))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			want := insightstest.TooMuchMemory
			if strings.HasPrefix(name, "Get") { // a filter picker, which has nothing to change
				want = insightstest.PickerTooMuchMemory
			}
			ae, ok := errors.AsType[*apperr.Error](ask())
			if !ok || ae.Code() != connect.CodeResourceExhausted || ae.Reason() != "QUERY_TOO_MUCH_MEMORY" || ae.Message() != want {
				t.Errorf("err = %v, want QUERY_TOO_MUCH_MEMORY: %s", ae, want)
			}
		})
	}
}

func TestQuery_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.Query(context.Background(), connect.NewRequest(&insightsv1.QueryRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestSegmentUsers_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.SegmentUsers(context.Background(), connect.NewRequest(&insightsv1.SegmentUsersRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGetFilterSchema_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetFilterSchema(context.Background(), connect.NewRequest(&commonv1.GetFilterSchemaRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGetGuide_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetGuide(context.Background(), connect.NewRequest(&insightsv1.GetGuideRequest{}))
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGetGuide(t *testing.T) {
	s := &server{}
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "proj"}})
	resp, err := s.GetGuide(ctx, connect.NewRequest(insightsv1.GetGuideRequest_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
	}.Build()))
	if err != nil {
		t.Fatalf("GetGuide: %v", err)
	}
	if want := guide.Text(insightsv1.InsightType_INSIGHT_TYPE_MAP); want == "" || resp.Msg.GetText() != want {
		t.Errorf("text = %q, want the guide of maps, %q", resp.Msg.GetText(), want)
	}
}

func TestGetPropertyValues_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetPropertyValues(context.Background(), connect.NewRequest(&insightsv1.GetPropertyValuesRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

// The bucketing timezone is server-authoritative: the handler must overwrite any
// client-supplied QueryRequest.timezone with the project's stored reporting_timezone
// before executing. We assert on the mutated request rather than the downstream
// result (the empty Executor fails execution, but the overwrite happens first).
func TestQuery_InjectsProjectTimezone_IgnoresClient(t *testing.T) {
	ctx := authn.SetInfo(context.Background(), &rpc.Principal{
		Project: &dbread.Project{ID: "test-project", ReportingTimezone: "Asia/Kolkata"},
	})
	s := &server{service: noClickHouse()}
	insightType := insightsv1.InsightType_INSIGHT_TYPE_TRENDS
	req := connect.NewRequest(insightsv1.QueryRequest_builder{
		Spec:     insightsv1.InsightQuerySpec_builder{InsightType: &insightType}.Build(),
		Timezone: proto.String("America/New_York"), // client-supplied; must be ignored
	}.Build())
	_, _ = s.Query(ctx, req) // fails downstream (no ClickHouse); we only check the override
	if got := req.Msg.GetTimezone(); got != "Asia/Kolkata" {
		t.Errorf("timezone = %q, want project's Asia/Kolkata (client value must be ignored)", got)
	}
}

// countingClickHouse answers every query with no rows and counts them.
type countingClickHouse struct {
	driver.Conn
	queries *atomic.Int32
}

func (c countingClickHouse) Query(context.Context, string, ...any) (driver.Rows, error) {
	c.queries.Add(1)
	return insightstest.NoRows{}, nil
}

func wantInvalidQuery(t *testing.T, err error) {
	t.Helper()
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code() != connect.CodeInvalidArgument || ae.Reason() != apperr.ReasonInvalidInsightQuery {
		t.Errorf("err = %v, want InvalidArgument %s", err, apperr.ReasonInvalidInsightQuery)
	}
}

// A spec over the size limit is refused before a query is built.
func TestQuery_RefusesASpecOverTheSizeLimit(t *testing.T) {
	var queries atomic.Int32
	s := &server{service: coreinsights.NewService(coreinsights.NewExecutor(countingClickHouse{queries: &queries}), redis.NewClient(&redis.Options{}))}
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "test-project"}})
	now := time.Now()
	_, err := s.Query(ctx, connect.NewRequest(insightsv1.QueryRequest_builder{
		Spec:        insightstest.OverMaxSize(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-time.Hour)), To: timestamppb.New(now)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
	}.Build()))
	wantInvalidQuery(t, err)
	if n := queries.Load(); n != 0 {
		t.Errorf("sent %d queries, want none", n)
	}
}

// A request over the size limit is refused before its query is built.
func TestSegmentUsers_RefusesARequestOverTheSizeLimit(t *testing.T) {
	var queries atomic.Int32
	s := &server{executor: coreinsights.NewExecutor(countingClickHouse{queries: &queries})}
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "test-project"}})
	now := time.Now()
	_, err := s.SegmentUsers(ctx, connect.NewRequest(insightsv1.SegmentUsersRequest_builder{
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-time.Hour)), To: timestamppb.New(now)}.Build(),
		Events:    insightstest.OverMaxSize().GetEvents(),
	}.Build()))
	wantInvalidQuery(t, err)
	if n := queries.Load(); n != 0 {
		t.Errorf("sent %d queries, want none", n)
	}
}

// Every page of one selection measures the same: its paging fields aren't
// counted, so a selection of exactly the size limit can still be paged, at any
// page size.
func TestSegmentUsers_MeasuresTheSelectionWithoutItsPagingFields(t *testing.T) {
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "test-project"}})
	for _, tc := range []struct {
		name string
		page func(*insightsv1.SegmentUsersRequest)
	}{
		{name: "a page token", page: func(req *insightsv1.SegmentUsersRequest) { req.SetPageToken(strings.Repeat("d", 255)) }},
		{name: "a page size", page: func(req *insightsv1.SegmentUsersRequest) { req.SetPageSize(1000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries atomic.Int32
			s := &server{executor: coreinsights.NewExecutor(countingClickHouse{queries: &queries})}
			req := segmentUsersOfSize(t, coreinsights.MaxSpecBytes)
			tc.page(req)
			if _, err := s.SegmentUsers(ctx, connect.NewRequest(req)); err != nil {
				t.Fatalf("err = %v, want the page answered", err)
			}
			if n := queries.Load(); n != 1 {
				t.Errorf("sent %d queries, want 1", n)
			}
		})
	}
}

// segmentUsersOfSize is a SegmentUsers request of exactly n encoded bytes,
// padded through one filter value.
func segmentUsersOfSize(t *testing.T, n int) *insightsv1.SegmentUsersRequest {
	t.Helper()
	filter := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String(""),
	}.Build()
	now := time.Now()
	req := insightsv1.SegmentUsersRequest_builder{
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-time.Hour)), To: timestamppb.New(now)}.Build(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String("view"), Filters: []*commonv1.PropertyFilter{filter}}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
	}.Build()
	// A step can grow the length prefixes around the value; the next one
	// settles them.
	for range 5 {
		size := proto.Size(req)
		if size == n {
			return req
		}
		filter.SetValue(strings.Repeat("v", len(filter.GetValue())+n-size))
	}
	t.Fatalf("no request of %d bytes", n)
	return nil
}

func TestQuery_PassesMaxAgeOn(t *testing.T) {
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "test-project"}})
	s := &server{service: coreinsights.NewService(coreinsights.NewExecutor(insightstest.Empty{}), redis.NewClient(&redis.Options{}))}
	now := time.Now()
	resp, err := s.Query(ctx, connect.NewRequest(insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("view")}.Build()}.Build()},
		}.Build(),
		// Too short to store, so the query runs without Redis.
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-time.Hour)), To: timestamppb.New(now)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
		MaxAge:      durationpb.New(time.Hour),
	}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Msg.HasComputedAt() {
		t.Error("no computed_at: max_age never reached the query")
	}
}

func TestQuery_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &server{}
	_, err := s.Query(ctx, connect.NewRequest(&insightsv1.QueryRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if code := connect.CodeOf(err); code != connect.CodeCanceled {
		t.Errorf("got code %v, want CodeCanceled", code)
	}
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) {
		t.Fatal("expected connect.Error")
	}
	if connectErr.Message() != "request canceled" {
		t.Errorf("got message %q, want %q", connectErr.Message(), "request canceled")
	}
}

// TestQuery_UnsupportedInsightType verifies the switch default arm: a known-bad enum value
// (proto/Go drift, not a real client value) is treated as a server-side bug and translated
// to CodeInternal. The handler reaches this path only via drift because protovalidate
// rejects unknown enum values at the interceptor; this test bypasses the interceptor by
// calling the handler directly. Locks in the contract that drift produces CodeInternal,
// not CodeInvalidArgument.
func TestQuery_UnsupportedInsightType(t *testing.T) {
	ctx := authn.SetInfo(context.Background(), &rpc.Principal{
		Project: &dbread.Project{ID: "test-project"},
	})
	s := &server{service: noClickHouse()}
	driftedType := insightsv1.InsightType(999)
	_, err := s.Query(ctx, connect.NewRequest(insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: &driftedType,
		}.Build(),
	}.Build()))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if code := connect.CodeOf(err); code != connect.CodeInternal {
		t.Errorf("got code %v, want CodeInternal", code)
	}
}

// TestQuery_InvalidBuildError verifies that a Build*Query failure returns CodeInvalidArgument
// tagged with ReasonInvalidInsightQuery. A trends request with a filter group that has no
// filters bypasses protovalidate (this test calls the handler directly) and triggers the
// builder error path, exercising the apperr.Invalid conversion for all Build* sites.
func TestQuery_InvalidBuildError(t *testing.T) {
	ctx := authn.SetInfo(context.Background(), &rpc.Principal{
		Project: &dbread.Project{ID: "test-project"},
	})
	s := &server{service: noClickHouse()}
	insightType := insightsv1.InsightType_INSIGHT_TYPE_TRENDS
	_, err := s.Query(ctx, connect.NewRequest(insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: &insightType,
			// A filter group with no filters triggers "group must contain at least one filter"
			// inside buildSingleFilterGroupCondition; this exercises the slog.WarnContext +
			// apperr.Invalid(ReasonInvalidInsightQuery, ...) path.
			FilterGroups: []*insightsv1.FilterGroup{{}},
		}.Build(),
	}.Build()))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("want apperr.Error, got %T: %v", err, err)
	}
	if ae.Code() != connect.CodeInvalidArgument {
		t.Errorf("want CodeInvalidArgument, got %v", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidInsightQuery {
		t.Errorf("want reason %q, got %q", apperr.ReasonInvalidInsightQuery, ae.Reason())
	}
}
