package insights_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// hasRule returns true if err is a *protovalidate.ValidationError and any of
// its violations has a rule id containing the given substring. Returns false
// for any other error type: strict matching prevents accidental false-positive
// matches against CEL compile-time diagnostics that may embed rule ids verbatim.
func hasRule(err error, ruleSubstring string) bool {
	var ve *protovalidate.ValidationError
	if !errors.As(err, &ve) {
		return false
	}
	for _, v := range ve.Violations {
		if strings.Contains(v.Proto.GetRuleId(), ruleSubstring) {
			return true
		}
	}
	return false
}

// validQueryAnchor is the fixed reference time used by validQueryRequest to keep
// time-range tests independent of wall-clock drift.
var validQueryAnchor = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// validQueryRequest returns a QueryRequest with all required fields populated.
// The TimeRange is anchored to a fixed time so tests that don't override it
// remain deterministic across runs.
func validQueryRequest() *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build()},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(validQueryAnchor),
			To:   timestamppb.New(validQueryAnchor.Add(24 * time.Hour)),
		}.Build(),
	}.Build()
}

func validUserFlowQueryRequest() *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
			UserFlow:    &insightsv1.UserFlowQuery{},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(validQueryAnchor),
			To:   timestamppb.New(validQueryAnchor.Add(24 * time.Hour)),
		}.Build(),
	}.Build()
}

func validTopKQueryRequest() *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
			TopK: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
			}.Build(),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(validQueryAnchor),
			To:   timestamppb.New(validQueryAnchor.Add(24 * time.Hour)),
		}.Build(),
	}.Build()
}

func validMapQueryRequest() *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
			Map:         &insightsv1.MapQuery{},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(validQueryAnchor),
			To:   timestamppb.New(validQueryAnchor.Add(24 * time.Hour)),
		}.Build(),
	}.Build()
}

// TestInsightTypeValidation exercises the required + defined_only constraints on InsightType.
func TestInsightTypeValidation(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		wantErr     bool
	}{
		{name: "valid_trends", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, wantErr: false},
		{name: "valid_funnel", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, wantErr: false},
		{name: "valid_retention", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, wantErr: false},
		{name: "valid_segmentation", insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, wantErr: false},
		{name: "valid_user_flow", insightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, wantErr: false},
		{name: "valid_top_k", insightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K, wantErr: false},
		{name: "valid_map", insightType: insightsv1.InsightType_INSIGHT_TYPE_MAP, wantErr: false},
		{name: "valid_how_often", insightType: insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, wantErr: false},
		{name: "valid_weekday_hour", insightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR, wantErr: false},
		{name: "valid_new_and_lost", insightType: insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST, wantErr: false},
		{name: "unspecified_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED, wantErr: true},
		{name: "undefined_value_rejected", insightType: 999, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW {
				req = validUserFlowQueryRequest()
			}
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
				req = validTopKQueryRequest()
			}
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_MAP {
				req = validMapQueryRequest()
			}
			req.GetSpec().SetInsightType(tt.insightType)
			err := protovalidate.Validate(req)
			if tt.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestQueryRequest_FunnelRetentionRequireEvents exercises the
// query_request.funnel_retention_require_events CEL rule: funnel and retention
// insight types require at least one event; trends and segmentation do not.
func TestQueryRequest_FunnelRetentionRequireEvents(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		events      []*insightsv1.EventQuery
		wantErr     bool
	}{
		{name: "funnel_zero_events_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, events: nil, wantErr: true},
		{name: "retention_zero_events_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, events: nil, wantErr: true},
		{name: "trends_zero_events_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, events: nil, wantErr: false},
		{name: "user_flow_zero_events_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, events: nil, wantErr: false},
		{name: "funnel_one_event_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build()}, wantErr: false},
		{name: "retention_one_event_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build()}, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW {
				req = validUserFlowQueryRequest()
			}
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents(tt.events)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !hasRule(err, "funnel_retention_require_events") {
					t.Errorf("expected rule funnel_retention_require_events in violations, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestUserFlowQueryValidation exercises user-flow-specific CEL rules on InsightQuerySpec.
func TestUserFlowQueryValidation(t *testing.T) {
	t.Run("property_requires_node_property", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetUserFlow(insightsv1.UserFlowQuery_builder{
			NodeKind: insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(),
		}.Build())
		err := protovalidate.Validate(req)
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if !hasRule(err, "user_flow_property_required") {
			t.Errorf("expected rule user_flow_property_required, got: %v", err)
		}
	})

	t.Run("empty_user_flow_valid", func(t *testing.T) {
		if err := protovalidate.Validate(validUserFlowQueryRequest()); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("user_flow_rejects_events", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()})
		err := protovalidate.Validate(req)
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if !hasRule(err, "user_flow_no_events") {
			t.Errorf("expected rule user_flow_no_events, got: %v", err)
		}
	})

	t.Run("user_flow_required_when_insight_type_is_user_flow", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().ClearUserFlow()
		if err := protovalidate.Validate(req); !hasRule(err, "user_flow_required") {
			t.Errorf("expected user_flow_required, got: %v", err)
		}
	})

	t.Run("user_flow_only_for_user_flow_insight_type", func(t *testing.T) {
		req := validQueryRequest() // TRENDS with events, otherwise valid
		req.GetSpec().SetUserFlow(&insightsv1.UserFlowQuery{})
		if err := protovalidate.Validate(req); !hasRule(err, "user_flow_only_for_user_flow") {
			t.Errorf("expected user_flow_only_for_user_flow, got: %v", err)
		}
	})

	t.Run("user_flow_rejects_session", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
			Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "user_flow_no_session") {
			t.Errorf("expected user_flow_no_session, got: %v", err)
		}
	})

	t.Run("user_flow_rejects_breakdowns", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$url")}.Build()})
		if err := protovalidate.Validate(req); !hasRule(err, "user_flow_no_breakdowns") {
			t.Errorf("expected user_flow_no_breakdowns, got: %v", err)
		}
	})

	t.Run("user_flow_rejects_breakdown_limit", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetBreakdownLimit(5)
		if err := protovalidate.Validate(req); !hasRule(err, "user_flow_no_breakdown_limit") {
			t.Errorf("expected user_flow_no_breakdown_limit, got: %v", err)
		}
	})

	t.Run("node_property_pattern_rejects_invalid_chars", func(t *testing.T) {
		req := validUserFlowQueryRequest()
		req.GetSpec().SetUserFlow(insightsv1.UserFlowQuery_builder{
			NodeKind:     insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(),
			NodeProperty: proto.String("bad prop"), // space is outside the field pattern
		}.Build())
		if err := protovalidate.Validate(req); err == nil {
			t.Error("expected validation error for node_property containing a space")
		}
	})

	// Range rules: 0 means unset (valid); the documented boundaries are valid;
	// just-outside values are rejected by their dedicated rule.
	rangeTests := []struct {
		name string
		mut  func(*insightsv1.UserFlowQuery)
		rule string // if "", expect the request to be valid
	}{
		{"max_hops_unset_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxHops(0) }, ""},
		{"max_hops_min_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxHops(1) }, ""},
		{"max_hops_max_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxHops(10) }, ""},
		{"max_hops_over_max", func(q *insightsv1.UserFlowQuery) { q.SetMaxHops(11) }, "user_flow_max_hops_range"},
		{"max_nodes_under_min", func(q *insightsv1.UserFlowQuery) { q.SetMaxNodes(1) }, "user_flow_max_nodes_range"},
		{"max_nodes_min_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxNodes(2) }, ""},
		{"max_nodes_max_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxNodes(50) }, ""},
		{"max_nodes_over_max", func(q *insightsv1.UserFlowQuery) { q.SetMaxNodes(51) }, "user_flow_max_nodes_range"},
		{"max_links_min_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxLinks(1) }, ""},
		{"max_links_max_ok", func(q *insightsv1.UserFlowQuery) { q.SetMaxLinks(500) }, ""},
		{"max_links_over_max", func(q *insightsv1.UserFlowQuery) { q.SetMaxLinks(501) }, "user_flow_max_links_range"},
	}
	for _, tt := range rangeTests {
		t.Run(tt.name, func(t *testing.T) {
			req := validUserFlowQueryRequest()
			tt.mut(req.GetSpec().GetUserFlow())
			err := protovalidate.Validate(req)
			if tt.rule == "" {
				if err != nil {
					t.Errorf("expected valid, got: %v", err)
				}
				return
			}
			if !hasRule(err, tt.rule) {
				t.Errorf("expected rule %s, got: %v", tt.rule, err)
			}
		})
	}
}

// A user flow that starts or ends at an event says which, and what else it asks is about that event.
func TestUserFlowAtAnEventValidation(t *testing.T) {
	event := func(kind string, filters ...*commonv1.PropertyFilter) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: &kind, Filters: filters}.Build()
	}
	viewed, bought := event("page_view"), event("purchase")
	within := func(d time.Duration) *durationpb.Duration { return durationpb.New(d) }
	for name, tc := range map[string]struct {
		flow insightsv1.UserFlowQuery_builder
		rule string // empty for a valid one
	}{
		"after":                  {insightsv1.UserFlowQuery_builder{After: viewed}, ""},
		"before":                 {insightsv1.UserFlowQuery_builder{Before: bought}, ""},
		"between":                {insightsv1.UserFlowQuery_builder{After: viewed, Before: bought}, ""},
		"from one to the next":   {insightsv1.UserFlowQuery_builder{After: bought, Before: bought}, ""},
		"who didn't get there":   {insightsv1.UserFlowQuery_builder{After: viewed, Before: bought, DidNotArrive: proto.Bool(true)}, ""},
		"any kind with a filter": {insightsv1.UserFlowQuery_builder{After: event("", equals("page", "pricing"))}, ""},
		"a second":               {insightsv1.UserFlowQuery_builder{After: viewed, Within: within(time.Second)}, ""},
		"thirty days":            {insightsv1.UserFlowQuery_builder{Before: bought, Within: within(30 * 24 * time.Hour)}, ""},
		"a step left out":        {insightsv1.UserFlowQuery_builder{Before: bought, LeaveOut: []string{"page_view"}}, ""},
		"left out of a visit":    {insightsv1.UserFlowQuery_builder{LeaveOut: []string{"page_view"}}, ""},
		"one move":               {insightsv1.UserFlowQuery_builder{After: viewed, MaxHops: proto.Int32(1)}, ""},
		"two moves between":      {insightsv1.UserFlowQuery_builder{After: viewed, Before: bought, MaxHops: proto.Int32(2)}, ""},
		"after nothing":          {insightsv1.UserFlowQuery_builder{After: event("")}, "event_named"},
		"before nothing":         {insightsv1.UserFlowQuery_builder{Before: event("")}, "event_named"},
		"by session":             {insightsv1.UserFlowQuery_builder{After: viewed, GroupBy: insightsv1.UserFlowQuery_GROUP_BY_SESSION.Enum()}, "event_counts_people"},
		"no event to be within":  {insightsv1.UserFlowQuery_builder{Within: within(time.Hour)}, "within_with_event"},
		"half a second":          {insightsv1.UserFlowQuery_builder{After: viewed, Within: within(time.Second / 2)}, "duration.gte"},
		"a second and a half":    {insightsv1.UserFlowQuery_builder{After: viewed, Within: within(3 * time.Second / 2)}, "within.whole_seconds"},
		"more than thirty days":  {insightsv1.UserFlowQuery_builder{After: viewed, Within: within(30*24*time.Hour + time.Second)}, "duration.gte_lte"},
		"no name to leave out":   {insightsv1.UserFlowQuery_builder{After: viewed, LeaveOut: []string{""}}, "string.min_len"},
		"left out twice":         {insightsv1.UserFlowQuery_builder{After: viewed, LeaveOut: []string{"a", "a"}}, "repeated.unique"},
		"nowhere to arrive":      {insightsv1.UserFlowQuery_builder{After: viewed, DidNotArrive: proto.Bool(true)}, "did_not_arrive_with_both"},
		"nowhere to come from":   {insightsv1.UserFlowQuery_builder{Before: bought, DidNotArrive: proto.Bool(true)}, "did_not_arrive_with_both"},
		"no room for a step":     {insightsv1.UserFlowQuery_builder{After: viewed, Before: bought, MaxHops: proto.Int32(1)}, "between_max_hops"},
	} {
		t.Run(name, func(t *testing.T) {
			req := validUserFlowQueryRequest()
			req.GetSpec().SetUserFlow(tc.flow.Build())
			err := protovalidate.Validate(req)
			if tc.rule == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if tc.rule != "" && !hasRule(err, tc.rule) {
				t.Errorf("want %s, got %v", tc.rule, err)
			}
		})
	}
}

// TestMapQueryValidation exercises the map-specific CEL rules on
// InsightQuerySpec. The country dimension is implied by the insight type, so the
// rules exist to keep everything that would compete with it unrepresentable.
func TestMapQueryValidation(t *testing.T) {
	t.Run("valid_bare_map", func(t *testing.T) {
		if err := protovalidate.Validate(validMapQueryRequest()); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("valid_scoped_map_with_metric", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetMap(insightsv1.MapQuery_builder{
			Scope:  commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			Metric: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("map_required_when_insight_type_is_map", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().ClearMap()
		if err := protovalidate.Validate(req); !hasRule(err, "map_required") {
			t.Errorf("expected map_required, got: %v", err)
		}
	})

	t.Run("map_rejected_for_other_insight_type", func(t *testing.T) {
		req := validQueryRequest()
		req.GetSpec().SetMap(&insightsv1.MapQuery{})
		if err := protovalidate.Validate(req); !hasRule(err, "map_only_for_map") {
			t.Errorf("expected map_only_for_map, got: %v", err)
		}
	})

	t.Run("map_rejects_events", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetEvents([]*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build(),
		})
		if err := protovalidate.Validate(req); !hasRule(err, "map_no_events") {
			t.Errorf("expected map_no_events, got: %v", err)
		}
	})

	t.Run("map_rejects_session", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
			Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "map_no_session") {
			t.Errorf("expected map_no_session, got: %v", err)
		}
	})

	t.Run("map_rejects_breakdowns", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$browser")}.Build()})
		if err := protovalidate.Validate(req); !hasRule(err, "map_no_breakdowns") {
			t.Errorf("expected map_no_breakdowns, got: %v", err)
		}
	})

	t.Run("map_rejects_breakdown_limit", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetBreakdownLimit(25)
		if err := protovalidate.Validate(req); !hasRule(err, "map_no_breakdown_limit") {
			t.Errorf("expected map_no_breakdown_limit, got: %v", err)
		}
	})

	t.Run("map_numeric_metric_requires_metric_property", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetMap(insightsv1.MapQuery_builder{
			Metric: insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "map_metric_property_required") {
			t.Errorf("expected map_metric_property_required, got: %v", err)
		}
		req.GetSpec().GetMap().SetMetricProperty("order_amount")
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("expected valid with metric_property, got error: %v", err)
		}
	})

	t.Run("map_counting_metric_rejects_metric_property", func(t *testing.T) {
		req := validMapQueryRequest()
		req.GetSpec().SetMap(insightsv1.MapQuery_builder{
			Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
			MetricProperty: proto.String("order_amount"),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "map_metric_property_only_for_numeric") {
			t.Errorf("expected map_metric_property_only_for_numeric, got: %v", err)
		}
	})
}

// TestTopKQueryValidation exercises top-k-specific CEL rules on InsightQuerySpec
// plus the field-level rules on TopKQuery.
func TestTopKQueryValidation(t *testing.T) {
	t.Run("valid_event_kind_dimension", func(t *testing.T) {
		if err := protovalidate.Validate(validTopKQueryRequest()); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("valid_property_dimension_with_scope_and_metric", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
			Property:  proto.String("$browser"),
			Scope:     commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			Metric:    insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
			Limit:     proto.Int32(5),
		}.Build())
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("valid_user_dimension_sum_metric", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension:      insightsv1.TopKQuery_DIMENSION_USER.Enum(),
			Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
			MetricProperty: proto.String("order_amount"),
		}.Build())
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
	})

	t.Run("top_k_required_when_insight_type_is_top_k", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().ClearTopK()
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_required") {
			t.Errorf("expected top_k_required, got: %v", err)
		}
	})

	t.Run("top_k_only_for_top_k_insight_type", func(t *testing.T) {
		req := validQueryRequest() // TRENDS with events, otherwise valid
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_only_for_top_k") {
			t.Errorf("expected top_k_only_for_top_k, got: %v", err)
		}
	})

	t.Run("top_k_rejects_events", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()})
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_no_events") {
			t.Errorf("expected top_k_no_events, got: %v", err)
		}
	})

	t.Run("top_k_rejects_session", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
			Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_no_session") {
			t.Errorf("expected top_k_no_session, got: %v", err)
		}
	})

	t.Run("top_k_rejects_breakdowns", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$url")}.Build()})
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_no_breakdowns") {
			t.Errorf("expected top_k_no_breakdowns, got: %v", err)
		}
	})

	t.Run("top_k_rejects_breakdown_limit", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetBreakdownLimit(5)
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_no_breakdown_limit") {
			t.Errorf("expected top_k_no_breakdown_limit, got: %v", err)
		}
	})

	t.Run("property_dimension_requires_property", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_property_required") {
			t.Errorf("expected top_k_property_required, got: %v", err)
		}
	})

	t.Run("property_forbidden_for_event_kind_dimension", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().GetTopK().SetProperty("$browser")
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_property_only_for_property_dimension") {
			t.Errorf("expected top_k_property_only_for_property_dimension, got: %v", err)
		}
	})

	t.Run("property_forbidden_for_user_dimension", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
			Property:  proto.String("$browser"),
		}.Build())
		if err := protovalidate.Validate(req); !hasRule(err, "top_k_property_only_for_property_dimension") {
			t.Errorf("expected top_k_property_only_for_property_dimension, got: %v", err)
		}
	})

	t.Run("property_pattern_rejects_invalid_chars", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
			Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(),
			Property:  proto.String("bad prop"), // space is outside the field pattern
		}.Build())
		if err := protovalidate.Validate(req); err == nil {
			t.Error("expected validation error for property containing a space")
		}
	})

	t.Run("dimension_unspecified_rejected", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().GetTopK().SetDimension(insightsv1.TopKQuery_DIMENSION_UNSPECIFIED)
		if err := protovalidate.Validate(req); err == nil {
			t.Error("expected validation error for unspecified dimension")
		}
	})

	t.Run("dimension_undefined_rejected", func(t *testing.T) {
		req := validTopKQueryRequest()
		undefined := insightsv1.TopKQuery_Dimension(999)
		req.GetSpec().GetTopK().SetDimension(undefined)
		if err := protovalidate.Validate(req); err == nil {
			t.Error("expected validation error for undefined dimension")
		}
	})

	// metric_property requirement for numeric metrics, mirrored from
	// event_query.property_required_for_numeric_agg.
	numericMetrics := []insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
	}
	for _, m := range numericMetrics {
		t.Run("metric_property_required_for_"+m.String(), func(t *testing.T) {
			req := validTopKQueryRequest()
			req.GetSpec().GetTopK().SetMetric(m)
			if err := protovalidate.Validate(req); !hasRule(err, "top_k_metric_property_required") {
				t.Errorf("expected top_k_metric_property_required, got: %v", err)
			}
		})
	}

	t.Run("metric_property_not_required_for_total", func(t *testing.T) {
		req := validTopKQueryRequest()
		req.GetSpec().GetTopK().SetMetric(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
		if err := protovalidate.Validate(req); err != nil {
			t.Errorf("expected valid, got: %v", err)
		}
	})

	// Per-user metrics are degenerate for the USER dimension and rejected; they
	// remain valid for PROPERTY/EVENT_KIND dimensions.
	for _, m := range []insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
		insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG,
	} {
		t.Run("user_dimension_rejects_"+m.String(), func(t *testing.T) {
			req := validTopKQueryRequest()
			req.GetSpec().SetTopK(insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
				Metric:    m.Enum(),
			}.Build())
			if err := protovalidate.Validate(req); !hasRule(err, "top_k_user_dimension_metric") {
				t.Errorf("expected top_k_user_dimension_metric, got: %v", err)
			}
		})
		t.Run("event_kind_dimension_accepts_"+m.String(), func(t *testing.T) {
			req := validTopKQueryRequest()
			req.GetSpec().GetTopK().SetMetric(m)
			if err := protovalidate.Validate(req); err != nil {
				t.Errorf("expected valid, got: %v", err)
			}
		})
	}

	// Limit bounds: 0 means unset (valid, builder defaults to 10); 100 is the cap.
	limitTests := []struct {
		name    string
		limit   int32
		wantErr bool
	}{
		{"limit_unset_ok", 0, false},
		{"limit_min_ok", 1, false},
		{"limit_max_ok", 100, false},
		{"limit_over_max", 101, true},
		{"limit_negative", -1, true},
	}
	for _, tt := range limitTests {
		t.Run(tt.name, func(t *testing.T) {
			req := validTopKQueryRequest()
			req.GetSpec().GetTopK().SetLimit(tt.limit)
			err := protovalidate.Validate(req)
			if tt.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("expected valid, got: %v", err)
			}
		})
	}
}

// TestEventQuery_PropertyRequiredForNumericAgg exercises the
// event_query.property_required_for_numeric_agg CEL rule: every type but
// TOTAL/UNIQUE_USERS/PER_USER_AVG requires a non-empty aggregation_property.
func TestEventQuery_PropertyRequiredForNumericAgg(t *testing.T) {
	tests := []struct {
		name        string
		aggregation insightsv1.AggregationType
		property    string
		wantErr     bool
	}{
		{name: "SUM_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_SUM, property: "", wantErr: true},
		{name: "AVG_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_AVG, property: "", wantErr: true},
		{name: "MIN_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_MIN, property: "", wantErr: true},
		{name: "MAX_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_MAX, property: "", wantErr: true},
		{name: "MODE_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_MODE, property: "", wantErr: true},
		{name: "DISTINCT_empty_property_rejected", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT, property: "", wantErr: true},
		{name: "SUM_with_property_accepted", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_SUM, property: "amount", wantErr: false},
		{name: "AVG_with_property_accepted", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_AVG, property: "amount", wantErr: false},
		{name: "TOTAL_empty_property_accepted", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, property: "", wantErr: false},
		{name: "UNIQUE_USERS_empty_property_accepted", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, property: "", wantErr: false},
		{name: "PER_USER_AVG_empty_property_accepted", aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, property: "", wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:               commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
				Aggregation:         tt.aggregation.Enum(),
				AggregationProperty: proto.String(tt.property),
			}.Build()})
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !hasRule(err, "property_required_for_numeric_agg") {
					t.Errorf("expected rule property_required_for_numeric_agg in violations, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestQueryRequest_GranularityMaxRange exercises the five
// query_request.granularity_{minute,hour,day,week,month}_max_range CEL rules.
// A fixed anchor time is used so boundary cases align exactly with the
// duration literals in CEL.
func TestQueryRequest_GranularityMaxRange(t *testing.T) {
	anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rng := func(d time.Duration) *commonv1.TimeRange {
		return commonv1.TimeRange_builder{
			From: timestamppb.New(anchor),
			To:   timestamppb.New(anchor.Add(d)),
		}.Build()
	}
	const (
		hour = time.Hour
		day  = 24 * time.Hour
	)
	tests := []struct {
		name        string
		granularity insightsv1.Granularity
		timeRange   *commonv1.TimeRange
		wantRule    string // empty means expect no error
	}{
		{name: "minute_within_6h", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: rng(5*hour + 59*time.Minute)},
		{name: "minute_just_under_6h", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: rng(6*hour - time.Nanosecond)},
		{name: "minute_at_6h", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: rng(6 * hour)},
		{name: "minute_over_6h", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: rng(6*hour + time.Minute), wantRule: "granularity_minute_max_range"},

		{name: "hour_within_14d", granularity: insightsv1.Granularity_GRANULARITY_HOUR, timeRange: rng(13 * day)},
		{name: "hour_just_under_336h", granularity: insightsv1.Granularity_GRANULARITY_HOUR, timeRange: rng(336*hour - time.Nanosecond)},
		{name: "hour_at_336h", granularity: insightsv1.Granularity_GRANULARITY_HOUR, timeRange: rng(336 * hour)},
		{name: "hour_over_14d", granularity: insightsv1.Granularity_GRANULARITY_HOUR, timeRange: rng(14*day + time.Minute), wantRule: "granularity_hour_max_range"},

		{name: "day_within_365d", granularity: insightsv1.Granularity_GRANULARITY_DAY, timeRange: rng(364 * day)},
		{name: "day_just_under_8760h", granularity: insightsv1.Granularity_GRANULARITY_DAY, timeRange: rng(8760*hour - time.Nanosecond)},
		{name: "day_at_8760h", granularity: insightsv1.Granularity_GRANULARITY_DAY, timeRange: rng(8760 * hour)},
		{name: "day_over_365d", granularity: insightsv1.Granularity_GRANULARITY_DAY, timeRange: rng(366 * day), wantRule: "granularity_day_max_range"},

		{name: "week_within_4y", granularity: insightsv1.Granularity_GRANULARITY_WEEK, timeRange: rng(3 * 365 * day)},
		{name: "week_just_under_35064h", granularity: insightsv1.Granularity_GRANULARITY_WEEK, timeRange: rng(35064*hour - time.Nanosecond)},
		{name: "week_at_35064h", granularity: insightsv1.Granularity_GRANULARITY_WEEK, timeRange: rng(35064 * hour)},
		{name: "week_over_4y", granularity: insightsv1.Granularity_GRANULARITY_WEEK, timeRange: rng(35064*hour + time.Minute), wantRule: "granularity_week_max_range"},

		{name: "month_within_10y", granularity: insightsv1.Granularity_GRANULARITY_MONTH, timeRange: rng(9 * 365 * day)},
		{name: "month_just_under_87660h", granularity: insightsv1.Granularity_GRANULARITY_MONTH, timeRange: rng(87660*hour - time.Nanosecond)},
		{name: "month_at_87660h", granularity: insightsv1.Granularity_GRANULARITY_MONTH, timeRange: rng(87660 * hour)},
		{name: "month_over_10y", granularity: insightsv1.Granularity_GRANULARITY_MONTH, timeRange: rng(87660*hour + time.Minute), wantRule: "granularity_month_max_range"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.SetGranularity(tt.granularity)
			req.SetTimeRange(tt.timeRange)
			err := protovalidate.Validate(req)
			if tt.wantRule == "" {
				if err != nil {
					t.Errorf("expected valid, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected rule %s violation, got nil", tt.wantRule)
			}
			if !hasRule(err, tt.wantRule) {
				t.Errorf("expected rule %s in violations, got: %v", tt.wantRule, err)
			}
		})
	}
}

// TestQueryRequest_GranularityMaxRange_EdgeRanges pins cross-rule ordering and
// degenerate-range handling: zero range and negative range are caught by
// from_before_to on TimeRange (not the granularity cap, regardless of which
// granularity is chosen), and nil time_range is caught by the field-level
// required guard before message-level CEL can dereference a nil submessage.
func TestQueryRequest_GranularityMaxRange_EdgeRanges(t *testing.T) {
	now := timestamppb.Now()
	zeroRange := commonv1.TimeRange_builder{From: now, To: now}.Build()
	negativeRange := commonv1.TimeRange_builder{
		From: timestamppb.New(now.AsTime().Add(time.Hour)),
		To:   timestamppb.New(now.AsTime()),
	}.Build()

	tests := []struct {
		name        string
		granularity insightsv1.Granularity
		timeRange   *commonv1.TimeRange
	}{
		{name: "zero_range_minute", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: zeroRange},
		{name: "zero_range_month", granularity: insightsv1.Granularity_GRANULARITY_MONTH, timeRange: zeroRange},
		{name: "negative_range_minute", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, timeRange: negativeRange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.SetGranularity(tt.granularity)
			req.SetTimeRange(tt.timeRange)
			err := protovalidate.Validate(req)
			if err == nil {
				t.Fatal("expected validation error, got nil")
			}
			if !hasRule(err, "from_before_to") {
				t.Errorf("expected from_before_to violation, got: %v", err)
			}
		})
	}

	t.Run("nil_time_range_rejected_by_required", func(t *testing.T) {
		req := validQueryRequest()
		req.SetGranularity(insightsv1.Granularity_GRANULARITY_MINUTE)
		req.ClearTimeRange()
		err := protovalidate.Validate(req)
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "time_range") {
			t.Errorf("expected time_range-related violation, got: %v", err)
		}
	})

	// over_cap_AND_negative_range pins which rule fires when from>to AND the absolute span
	// would also exceed the granularity cap. Because CEL evaluates `to - from` as a negative
	// duration (which is trivially <= duration('6h')), only from_before_to fires; the granularity
	// cap rule short-circuits. Pinning both halves protects against future CEL changes.
	t.Run("over_cap_AND_negative_range_reports_only_from_before_to", func(t *testing.T) {
		req := validQueryRequest()
		req.SetGranularity(insightsv1.Granularity_GRANULARITY_MINUTE)
		req.SetTimeRange(commonv1.TimeRange_builder{
			From: timestamppb.New(validQueryAnchor.Add(7 * time.Hour)),
			To:   timestamppb.New(validQueryAnchor),
		}.Build())
		err := protovalidate.Validate(req)
		if !hasRule(err, "from_before_to") {
			t.Errorf("expected from_before_to violation, got: %v", err)
		}
		if hasRule(err, "granularity_minute_max_range") {
			t.Errorf("did not expect granularity_minute_max_range to fire on negative duration, got: %v", err)
		}
	})
}

// TestQueryRequest_GranularityMaxRange_AllInsightTypes pins the CLAUDE.md claim that
// the granularity caps fire regardless of insight_type, even though funnel and
// segmentation builders ignore granularity at query-build time.
func TestQueryRequest_GranularityMaxRange_AllInsightTypes(t *testing.T) {
	twoEvents := []*insightsv1.EventQuery{
		insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("step_a")}.Build()}.Build(),
		insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("step_b")}.Build()}.Build(),
	}
	overCap := commonv1.TimeRange_builder{
		From: timestamppb.New(validQueryAnchor),
		To:   timestamppb.New(validQueryAnchor.Add(7 * time.Hour)), // > 6h MINUTE cap
	}.Build()

	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		events      []*insightsv1.EventQuery
	}{
		{name: "trends", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, events: twoEvents},
		{name: "segmentation", insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, events: twoEvents},
		{name: "funnel", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, events: twoEvents},
		{name: "retention", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, events: twoEvents},
		{name: "top_k", insightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K, events: nil},
		{name: "map", insightType: insightsv1.InsightType_INSIGHT_TYPE_MAP, events: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
				req = validTopKQueryRequest()
			}
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_MAP {
				req = validMapQueryRequest()
			}
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents(tt.events)
			req.SetGranularity(insightsv1.Granularity_GRANULARITY_MINUTE)
			req.SetTimeRange(overCap)
			err := protovalidate.Validate(req)
			if !hasRule(err, "granularity_minute_max_range") {
				t.Errorf("expected granularity_minute_max_range to fire for %s, got: %v", tt.name, err)
			}
		})
	}
}

// TestGranularityValidation exercises the required + defined_only + not_in:[0]
// constraints on Granularity. UNSPECIFIED is rejected at the field level.
// Uses a 1-hour time range that satisfies every granularity's max-range cap so
// the field-level validation is exercised in isolation from the message-level caps.
func TestGranularityValidation(t *testing.T) {
	smallRange := commonv1.TimeRange_builder{
		From: timestamppb.New(validQueryAnchor),
		To:   timestamppb.New(validQueryAnchor.Add(time.Hour)),
	}.Build()
	tests := []struct {
		name        string
		granularity insightsv1.Granularity
		wantErr     bool
		wantField   string // when wantErr, the violation should reference this field name
	}{
		{name: "valid_minute", granularity: insightsv1.Granularity_GRANULARITY_MINUTE, wantErr: false},
		{name: "valid_hour", granularity: insightsv1.Granularity_GRANULARITY_HOUR, wantErr: false},
		{name: "valid_day", granularity: insightsv1.Granularity_GRANULARITY_DAY, wantErr: false},
		{name: "valid_week", granularity: insightsv1.Granularity_GRANULARITY_WEEK, wantErr: false},
		{name: "valid_month", granularity: insightsv1.Granularity_GRANULARITY_MONTH, wantErr: false},
		{name: "unspecified_rejected", granularity: insightsv1.Granularity_GRANULARITY_UNSPECIFIED, wantErr: true, wantField: "granularity"},
		{name: "undefined_value_rejected", granularity: 999, wantErr: true, wantField: "granularity"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.SetGranularity(tt.granularity)
			req.SetTimeRange(smallRange)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantField != "" && !strings.Contains(err.Error(), tt.wantField) {
					t.Errorf("expected violation referencing field %q, got: %v", tt.wantField, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestFunnelOnlyConversionWindow exercises the funnel_only_conversion_window CEL rule.
// The rule changed semantics this PR, from "conversion_window_seconds == 0" to
// "!has(this.conversion_window)", so any *set* (even zero-Duration) field on a non-funnel
// insight type now fails validation.
func TestFunnelOnlyConversionWindow(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		window      *durationpb.Duration
		wantErr     bool
		wantRule    string
	}{
		{
			name:        "funnel with window: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
			window:      durationpb.New(1 * time.Hour),
		},
		{
			name:        "funnel without window: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
			window:      nil,
		},
		{
			name:        "trends without window: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
			window:      nil,
		},
		{
			name:        "trends with explicit window: rejected",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
			window:      durationpb.New(1 * time.Hour),
			wantErr:     true,
			wantRule:    "funnel_only_conversion_window",
		},
		{
			name:        "retention with window: rejected",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
			window:      durationpb.New(30 * time.Minute),
			wantErr:     true,
			wantRule:    "funnel_only_conversion_window",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetConversionWindow(tt.window)
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_FUNNEL ||
				tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_RETENTION {
				req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), insightsv1.EventQuery_builder{
					Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
				}.Build()))
			}
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestFunnelOnlyStepTiming exercises the funnel_only_step_timing CEL rule.
// include_step_timing must be false on non-funnel requests.
func TestFunnelOnlyStepTiming(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		include     bool
		wantErr     bool
		wantRule    string
	}{
		{
			name:        "funnel with include_step_timing=true: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
			include:     true,
		},
		{
			name:        "funnel with include_step_timing=false: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
			include:     false,
		},
		{
			name:        "trends with include_step_timing=false: accepted",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
			include:     false,
		},
		{
			name:        "trends with include_step_timing=true: rejected",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
			include:     true,
			wantErr:     true,
			wantRule:    "funnel_only_step_timing",
		},
		{
			name:        "segmentation with include_step_timing=true: rejected",
			insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION,
			include:     true,
			wantErr:     true,
			wantRule:    "funnel_only_step_timing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetIncludeStepTiming(tt.include)
			if tt.insightType == insightsv1.InsightType_INSIGHT_TYPE_FUNNEL {
				req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), insightsv1.EventQuery_builder{
					Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
				}.Build()))
			}
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestFunnelSameProperties covers which insights take same_properties, and which names it takes.
func TestFunnelSameProperties(t *testing.T) {
	const (
		funnel    = insightsv1.InsightType_INSIGHT_TYPE_FUNNEL
		retention = insightsv1.InsightType_INSIGHT_TYPE_RETENTION
		trends    = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
	)
	for _, tt := range []struct {
		name        string
		insightType insightsv1.InsightType
		properties  []string
		wantRule    string
	}{
		{"a funnel by a property of its own", funnel, []string{"attempt_id"}, ""},
		{"a funnel by one of pug's properties", funnel, []string{"$pathname"}, ""},
		{"a funnel by person", funnel, nil, ""},
		{"trends without it", trends, nil, ""},
		{"trends with it", trends, []string{"attempt_id"}, "funnel_only_same_properties"},
		{"retention with it", retention, []string{"attempt_id"}, "funnel_only_same_properties"},
		{"two properties", funnel, []string{"order_id", "attempt_id"}, "repeated.max_items"},
		{"an empty name", funnel, []string{""}, "string.pattern"},
		{"a name with a quote", funnel, []string{"attempt'id"}, "string.pattern"},
		{"a name that is too long", funnel, []string{strings.Repeat("a", 1025)}, "string.max_len"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetSameProperties(tt.properties)
			err := protovalidate.Validate(req)
			if tt.wantRule == "" {
				if err != nil {
					t.Errorf("expected valid, got error: %v", err)
				}
				return
			}
			if !hasRule(err, tt.wantRule) {
				t.Errorf("got %v, want rule %s", err, tt.wantRule)
			}
		})
	}
}

// Only a funnel has points of its own to include.
func TestFunnelIncludePoints(t *testing.T) {
	for _, insightType := range []insightsv1.InsightType{
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
	} {
		req := validQueryRequest()
		req.GetSpec().SetInsightType(insightType)
		for _, include := range []bool{false, true} {
			req.GetSpec().SetIncludePoints(include)
			refused := hasRule(protovalidate.Validate(req), "funnel_only_points")
			if want := include && insightType != insightsv1.InsightType_INSIGHT_TYPE_FUNNEL; refused != want {
				t.Errorf("%s with include_points %v is refused: %v, want %v", insightType, include, refused, want)
			}
		}
	}
}

// TestFunnelBreakdownStep covers which insights take breakdown_step, and which of their steps it can be.
func TestFunnelBreakdownStep(t *testing.T) {
	const (
		funnel    = insightsv1.InsightType_INSIGHT_TYPE_FUNNEL
		retention = insightsv1.InsightType_INSIGHT_TYPE_RETENTION
		trends    = insightsv1.InsightType_INSIGHT_TYPE_TRENDS

		onlySplitFunnel = "insight_query_spec.breakdown_step_only_split_funnel"
		beforeLast      = "insight_query_spec.breakdown_step_before_last"
	)
	for _, tt := range []struct {
		name        string
		insightType insightsv1.InsightType
		steps       int
		split       bool
		step        *int32
		wantRules   []string
	}{
		{"a step between the first and the last", funnel, 3, true, proto.Int32(2), nil},
		{"the first step, by its number", funnel, 3, true, proto.Int32(1), nil},
		{"the first step, which is also the last", funnel, 1, true, proto.Int32(1), nil},
		{"no step", funnel, 3, true, nil, nil},
		{"trends without it", trends, 1, true, nil, nil},
		{"the 19th of 20 steps", funnel, 20, true, proto.Int32(19), nil},
		{"the last step", funnel, 3, true, proto.Int32(3), []string{beforeLast}},
		{"a step it doesn't have", funnel, 3, true, proto.Int32(4), []string{beforeLast}},
		{"step 0", funnel, 3, true, proto.Int32(0), []string{"int32.gte_lte"}},
		{"a step beyond the 20th", funnel, 3, true, proto.Int32(21), []string{"int32.gte_lte", beforeLast}},
		{"a funnel without breakdowns", funnel, 3, false, proto.Int32(2), []string{onlySplitFunnel}},
		{"trends", trends, 3, true, proto.Int32(2), []string{onlySplitFunnel}},
		{"retention", retention, 3, true, proto.Int32(1), []string{onlySplitFunnel}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents(slices.Repeat(req.GetSpec().GetEvents()[:1], tt.steps))
			if tt.split {
				req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("plan")}.Build()})
			}
			if tt.step != nil {
				req.GetSpec().SetBreakdownStep(*tt.step)
			}
			err := protovalidate.Validate(req)
			if len(tt.wantRules) == 0 && err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
			for _, rule := range tt.wantRules {
				if !hasRule(err, rule) {
					t.Errorf("got %v, want rule %s", err, rule)
				}
			}
		})
	}
}

// TestConversionWindowMinimum verifies the field-level duration.gte = {seconds: 1}
// constraint: sub-second windows must be rejected at the boundary, since windowFunnel
// only accepts whole-second windows.
func TestConversionWindowMinimum(t *testing.T) {
	tests := []struct {
		name    string
		window  *durationpb.Duration
		wantErr bool
	}{
		{name: "1s: accepted", window: durationpb.New(1 * time.Second)},
		{name: "1h: accepted", window: durationpb.New(1 * time.Hour)},
		{name: "500ms: rejected (sub-second)", window: durationpb.New(500 * time.Millisecond), wantErr: true},
		{name: "0s: rejected (sub-second)", window: durationpb.New(0), wantErr: true},
		{name: "negative: rejected", window: durationpb.New(-1 * time.Second), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL)
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
			}.Build()))
			req.GetSpec().SetConversionWindow(tt.window)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestConversionWindowWholeSeconds verifies the conversion_window.whole_seconds CEL rule:
// fractional-second durations are rejected at the boundary because windowFunnel only
// accepts integer seconds (sub-second precision would silently truncate).
func TestConversionWindowWholeSeconds(t *testing.T) {
	tests := []struct {
		name    string
		window  *durationpb.Duration
		wantErr bool
	}{
		{name: "1s: accepted", window: durationpb.New(1 * time.Second)},
		{name: "30s: accepted", window: durationpb.New(30 * time.Second)},
		{name: "1h: accepted", window: durationpb.New(1 * time.Hour)},
		{name: "1500ms: rejected (sub-second precision)", window: durationpb.New(1500 * time.Millisecond), wantErr: true},
		{name: "1s + 1ns: rejected", window: durationpb.New(time.Second + time.Nanosecond), wantErr: true},
		{name: "2700ms: rejected", window: durationpb.New(2700 * time.Millisecond), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL)
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
			}.Build()))
			req.GetSpec().SetConversionWindow(tt.window)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !hasRule(err, "conversion_window.whole_seconds") {
					t.Errorf("expected rule conversion_window.whole_seconds in violations, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestStepTiming_DistributionExactly8Buckets exercises the StepTiming.distribution
// repeated min_items: 8 / max_items: 8 constraint. StepTiming is a response message
// (server-emitted), so this rule mainly protects against future server-side paths
// that construct StepTiming outside newStepTiming(). The rule is verified by
// constructing StepTiming directly and validating.
func TestStepTiming_DistributionExactly8Buckets(t *testing.T) {
	mkBuckets := func(n int) []*insightsv1.DistributionBucket {
		out := make([]*insightsv1.DistributionBucket, n)
		for i := range out {
			out[i] = insightsv1.DistributionBucket_builder{Label: proto.String("bucket"), Count: proto.Int64(0)}.Build()
		}
		return out
	}
	tests := []struct {
		name    string
		n       int
		wantErr bool
	}{
		{name: "seven_rejected", n: 7, wantErr: true},
		{name: "eight_accepted", n: 8, wantErr: false},
		{name: "nine_rejected", n: 9, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := insightsv1.StepTiming_builder{Distribution: mkBuckets(tt.n)}.Build()
			err := protovalidate.Validate(st)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected validation error for %d-bucket distribution, got nil", tt.n)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid 8-bucket distribution, got error: %v", err)
			}
		})
	}
}

// mkSequentialEvents returns n EventQuery values with kinds step_0, step_1, ...
// Used by tests that need to exercise per-event-count CEL rules.
func mkSequentialEvents(n int) []*insightsv1.EventQuery {
	events := make([]*insightsv1.EventQuery, n)
	for i := range events {
		events[i] = insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String(fmt.Sprintf("step_%d", i))}.Build(),
		}.Build()
	}
	return events
}

// TestFunnelMaxSteps exercises the funnel_max_steps CEL rule:
// funnel insights cap at 20 steps; other insight types are unaffected.
func TestFunnelMaxSteps(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		n           int
		wantErr     bool
		wantRule    string
	}{
		{name: "funnel_1_step_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, n: 1},
		{name: "funnel_20_steps_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, n: 20},
		{name: "funnel_21_steps_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, n: 21, wantErr: true, wantRule: "funnel_max_steps"},
		// Cap fires only on funnel; trends accepts arbitrarily many events.
		{name: "trends_30_events_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, n: 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents(mkSequentialEvents(tt.n))
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestRetentionMaxEvents exercises the retention_max_events CEL rule:
// retention accepts at most 2 events (start + optional return).
func TestRetentionMaxEvents(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		n           int
		wantErr     bool
		wantRule    string
	}{
		{name: "retention_1_event_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, n: 1},
		{name: "retention_2_events_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, n: 2},
		{name: "retention_3_events_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, n: 3, wantErr: true, wantRule: "retention_max_events"},
		// Cap fires only on retention; trends accepts arbitrarily many events.
		{name: "trends_5_events_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, n: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents(mkSequentialEvents(tt.n))
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestUniqueBreakdownProperties exercises the unique_breakdown_properties CEL rule:
// duplicate breakdown property names produce silently wrong aggregation, so reject early.
func TestUniqueBreakdownProperties(t *testing.T) {
	bd := func(prop string) *insightsv1.Breakdown {
		return insightsv1.Breakdown_builder{Property: proto.String(prop)}.Build()
	}
	tests := []struct {
		name       string
		breakdowns []*insightsv1.Breakdown
		wantErr    bool
		wantRule   string
	}{
		{name: "no_breakdowns_accepted", breakdowns: nil},
		{name: "single_breakdown_accepted", breakdowns: []*insightsv1.Breakdown{bd("$country")}},
		{name: "two_unique_breakdowns_accepted", breakdowns: []*insightsv1.Breakdown{bd("$country"), bd("$browser")}},
		{name: "two_duplicate_breakdowns_rejected", breakdowns: []*insightsv1.Breakdown{bd("$country"), bd("$country")}, wantErr: true, wantRule: "unique_breakdown_properties"},
		{name: "duplicate_among_three_rejected", breakdowns: []*insightsv1.Breakdown{bd("$country"), bd("$browser"), bd("$country")}, wantErr: true, wantRule: "unique_breakdown_properties"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetBreakdowns(tt.breakdowns)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestBreakdownLimitRequiresBreakdowns exercises the breakdown_limit_requires_breakdowns
// CEL rule: a non-zero breakdown_limit without any breakdowns is a no-op (likely a client mistake).
func TestBreakdownLimitRequiresBreakdowns(t *testing.T) {
	bd := []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()}
	tests := []struct {
		name       string
		limit      int32
		breakdowns []*insightsv1.Breakdown
		wantErr    bool
		wantRule   string
	}{
		{name: "limit_zero_no_breakdowns_accepted", limit: 0, breakdowns: nil},
		{name: "limit_zero_with_breakdowns_accepted", limit: 0, breakdowns: bd},
		{name: "limit_set_with_breakdowns_accepted", limit: 10, breakdowns: bd},
		{name: "limit_set_no_breakdowns_rejected", limit: 10, breakdowns: nil, wantErr: true, wantRule: "breakdown_limit_requires_breakdowns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetBreakdownLimit(tt.limit)
			req.GetSpec().SetBreakdowns(tt.breakdowns)
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestSegmentationNoBreakdowns exercises the segmentation_no_breakdowns CEL rule:
// segmentation insights ignore breakdowns at query-build time, so reject at the boundary.
func TestSegmentationNoBreakdowns(t *testing.T) {
	bd := []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()}
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		breakdowns  []*insightsv1.Breakdown
		wantErr     bool
		wantRule    string
	}{
		{name: "trends_with_breakdowns_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, breakdowns: bd},
		{name: "funnel_with_breakdowns_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, breakdowns: bd},
		{name: "retention_with_breakdowns_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, breakdowns: bd},
		{name: "segmentation_no_breakdowns_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, breakdowns: nil},
		{name: "segmentation_with_breakdowns_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, breakdowns: bd, wantErr: true, wantRule: "segmentation_no_breakdowns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetBreakdowns(tt.breakdowns)
			// Funnel and retention require at least one event (already provided by validQueryRequest);
			// no extra setup needed.
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// TestNumericAggOnlyTrendsSegmentation exercises the numeric_agg_only_trends_segmentation CEL rule:
// SUM/AVG/MIN/MAX are only meaningful for trends and segmentation; funnel and retention reject them.
func TestNumericAggOnlyTrendsSegmentation(t *testing.T) {
	tests := []struct {
		name        string
		insightType insightsv1.InsightType
		agg         insightsv1.AggregationType
		wantErr     bool
		wantRule    string
	}{
		{name: "trends_SUM_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, agg: insightsv1.AggregationType_AGGREGATION_TYPE_SUM},
		{name: "trends_AVG_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS, agg: insightsv1.AggregationType_AGGREGATION_TYPE_AVG},
		{name: "segmentation_MIN_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, agg: insightsv1.AggregationType_AGGREGATION_TYPE_MIN},
		{name: "funnel_SUM_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, agg: insightsv1.AggregationType_AGGREGATION_TYPE_SUM, wantErr: true, wantRule: "numeric_agg_only_trends_segmentation"},
		{name: "retention_MAX_rejected", insightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION, agg: insightsv1.AggregationType_AGGREGATION_TYPE_MAX, wantErr: true, wantRule: "numeric_agg_only_trends_segmentation"},
		// TOTAL is non-numeric; allowed on every insight type.
		{name: "funnel_TOTAL_accepted", insightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, agg: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(tt.insightType)
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:               commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
				Aggregation:         tt.agg.Enum(),
				AggregationProperty: proto.String("amount"), // satisfies property_required_for_numeric_agg
			}.Build()})
			err := protovalidate.Validate(req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if tt.wantRule != "" && !hasRule(err, tt.wantRule) {
					t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
		})
	}
}

// Every insight takes an aggregation type or refuses it with a rule of its own. A type added to the enum counts as
// refused until it is listed here, so none gets into an insight that doesn't know it and would count its events instead.
func TestAggregationTypesOfEachInsight(t *testing.T) {
	counts := []insightsv1.AggregationType{insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED, aggTotal, aggUnique, aggPerUser}
	mergeable := append(slices.Clone(counts), aggSum, aggAvg, aggMin, aggMax)
	all := append(slices.Clone(mergeable), aggPercentile, aggTrimmed, aggMode, aggDistinct, aggStddev)

	events := func(typ insightsv1.InsightType) func(insightsv1.AggregationType) *insightsv1.QueryRequest {
		return func(agg insightsv1.AggregationType) *insightsv1.QueryRequest {
			req := validQueryRequest()
			ev := amounts("purchase", agg)
			if agg == aggPercentile {
				ev.SetPercentile(50)
			}
			req.GetSpec().SetInsightType(typ)
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{ev})
			if typ == insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE {
				req.SetGranularity(insightsv1.Granularity_GRANULARITY_HOUR)
			}
			return req
		}
	}
	for _, c := range []struct {
		name    string
		request func(insightsv1.AggregationType) *insightsv1.QueryRequest
		takes   []insightsv1.AggregationType
		rule    string
	}{
		{"trends", events(insightsv1.InsightType_INSIGHT_TYPE_TRENDS), all, ""},
		{"segmentation", events(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION), all, ""},
		{"funnel", events(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL), counts, "numeric_agg_only_trends_segmentation"},
		{"retention", events(insightsv1.InsightType_INSIGHT_TYPE_RETENTION), counts, "numeric_agg_only_trends_segmentation"},
		{"usual range", events(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE), counts[:3], "usual_range_one_count"},
		{"how often", events(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN), append(slices.Clone(counts[:2]), aggSum), "how_often_one_event"},
		{"weekday and hour", events(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR), counts[:3], "weekday_hour_one_count"},
		{"new and lost", events(insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST), counts, "numeric_agg_only_trends_segmentation"},
		{"top k", func(agg insightsv1.AggregationType) *insightsv1.QueryRequest {
			req := validTopKQueryRequest()
			req.GetSpec().GetTopK().SetMetric(agg)
			req.GetSpec().GetTopK().SetMetricProperty("amount")
			return req
		}, mergeable, "top_k_query.metric_supported"},
		{"map", func(agg insightsv1.AggregationType) *insightsv1.QueryRequest {
			req := validMapQueryRequest()
			req.GetSpec().GetMap().SetMetric(agg)
			if !slices.Contains(counts, agg) {
				req.GetSpec().GetMap().SetMetricProperty("amount")
			}
			return req
		}, mergeable, "map_query.metric_supported"},
	} {
		for value, name := range insightsv1.AggregationType_name {
			agg := insightsv1.AggregationType(value)
			switch err := protovalidate.Validate(c.request(agg)); {
			case slices.Contains(c.takes, agg):
				if err != nil {
					t.Errorf("%s refuses %s: %v", c.name, name, err)
				}
			case !hasRule(err, c.rule):
				t.Errorf("%s with %s: %v, want the rule %s", c.name, name, err, c.rule)
			}
		}
	}
}

func TestPercentileValidation(t *testing.T) {
	for _, c := range []struct {
		name       string
		agg        insightsv1.AggregationType
		percentile *float64
		wantRule   string
	}{
		{"the median", aggPercentile, proto.Float64(50), ""},
		{"the lowest", aggPercentile, proto.Float64(1), ""},
		{"the highest", aggPercentile, proto.Float64(99.9), ""},
		{"no percentile", aggPercentile, nil, "event_query.percentile_with_percentile"},
		{"an average with one", aggAvg, proto.Float64(50), "event_query.percentile_with_percentile"},
		{"a count with one", aggTotal, proto.Float64(50), "event_query.percentile_with_percentile"},
		{"below the lowest", aggPercentile, proto.Float64(0.9), "double.gte_lte"},
		{"above the highest", aggPercentile, proto.Float64(99.95), "double.gte_lte"},
		{"no number", aggPercentile, proto.Float64(math.NaN()), "double.gte_lte"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			ev := amounts("purchase", c.agg)
			if c.percentile != nil {
				ev.SetPercentile(*c.percentile)
			}
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{ev})
			err := protovalidate.Validate(req)
			if c.wantRule == "" && err != nil || c.wantRule != "" && !hasRule(err, c.wantRule) {
				t.Errorf("%v, want the rule %q", err, c.wantRule)
			}
		})
	}
}

func TestFormulaValidation(t *testing.T) {
	formula := func(expression string) *insightsv1.Formula {
		return insightsv1.Formula_builder{Expression: proto.String(expression)}.Build()
	}
	tests := []struct {
		name     string
		change   func(*insightsv1.InsightQuerySpec)
		wantRule string
	}{
		{name: "trends_accepted", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{formula("A * 100")})
			s.GetEvents()[0].SetHidden(true)
		}},
		{name: "funnel_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL)
			s.SetFormulas([]*insightsv1.Formula{formula("A")})
		}, wantRule: "formulas_only_trends"},
		{name: "no_events_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetEvents(nil)
			s.SetFormulas([]*insightsv1.Formula{formula("1")})
		}, wantRule: "formulas_only_trends"},
		{name: "hidden_without_formula_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].SetHidden(true)
		}, wantRule: "hidden_needs_formula"},
		{name: "eleven_formulas_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			for range 11 {
				s.SetFormulas(append(s.GetFormulas(), formula("A")))
			}
		}, wantRule: "repeated.max_items"},
		{name: "unset_expression_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Name: proto.String("Rate")}.Build()})
		}, wantRule: "required"},
		{name: "empty_expression_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{formula("")})
		}, wantRule: "string.pattern"},
		{name: "caret_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{formula("A ^ 2")})
		}, wantRule: "string.pattern"},
		{name: "long_expression_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{formula(strings.Repeat("A+", 100) + "A")})
		}, wantRule: "string.max_len"},
		{name: "long_name_rejected", change: func(s *insightsv1.InsightQuerySpec) {
			s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A"), Name: proto.String(strings.Repeat("n", 101))}.Build()})
		}, wantRule: "string.max_len"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validQueryRequest()
			tt.change(req.GetSpec())
			err := protovalidate.Validate(req)
			if tt.wantRule == "" {
				if err != nil {
					t.Errorf("expected valid, got error: %v", err)
				}
				return
			}
			if !hasRule(err, tt.wantRule) {
				t.Errorf("expected rule %q in violations, got: %v", tt.wantRule, err)
			}
		})
	}
}

func TestSessionQueryValidation(t *testing.T) {
	validSessionReq := func() *insightsv1.QueryRequest {
		req := validQueryRequest()
		req.GetSpec().SetEvents(nil)
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
			Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
		}.Build())
		return req
	}

	cases := []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"valid_trends_sessions", func(*insightsv1.QueryRequest) {}, ""},
		{"valid_segmentation_avg_duration", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION)
		}, ""},
		{"session_rejects_events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()})
		}, "session_no_events"},
		{"session_rejects_funnel", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL)
		}, "session_only_trends_segmentation"},
		{"entry_requires_breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_ENTRY)
		}, "session_page_metrics_require_trends_breakdown"},
		{"entry_accepts_trends_breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_ENTRY)
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$url")}.Build()})
		}, ""},
		{"entry_rejects_two_breakdowns", func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_ENTRY)
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{
				insightsv1.Breakdown_builder{Property: proto.String("$url")}.Build(),
				insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build(),
			})
		}, "session_page_metrics_require_trends_breakdown"},
		{"exit_rejects_segmentation", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_EXIT)
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$url")}.Build()})
		}, "session_page_metrics_require_trends_breakdown"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := validSessionReq()
			c.mutate(req)
			err := protovalidate.Validate(req)
			if c.wantRule == "" {
				if err != nil {
					t.Fatalf("expected valid, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error, got nil")
			}
			if !hasRule(err, c.wantRule) {
				t.Fatalf("expected rule %q, got %v", c.wantRule, err)
			}
		})
	}
}

// sessionStatsReq is a valid SESSION_STATS request: the four stat strip metrics
// over validQueryRequest's day, scoped to page_view.
func sessionStatsReq() *insightsv1.QueryRequest {
	req := validQueryRequest()
	req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS)
	req.GetSpec().SetEvents(nil)
	req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
		Metrics: []insightsv1.SessionMetric{
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
			insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION,
			insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
			insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
		},
		Scope: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
	}.Build())
	return req
}

func statsRange(from, to time.Time) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
}

func countryIsUS() *insightsv1.FilterGroup {
	return insightsv1.FilterGroup_builder{
		Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"),
			Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("US"),
		}.Build()},
	}.Build()
}

func TestSessionStatsValidation(t *testing.T) {
	day := 24 * time.Hour
	a := validQueryAnchor
	metrics := func(ms ...insightsv1.SessionMetric) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.GetSpec().GetSession().SetMetrics(ms) }
	}
	window := func(from, to, cfrom, cto time.Time, g insightsv1.Granularity) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.SetTimeRange(statsRange(from, to))
			req.SetComparisonTimeRange(statsRange(cfrom, cto))
			req.SetGranularity(g)
		}
	}
	sessionTrends := func(req *insightsv1.QueryRequest) {
		req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
		req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)
		req.GetSpec().GetSession().SetMetrics(nil)
	}
	dayG := insightsv1.Granularity_GRANULARITY_DAY

	cases := []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"valid_four_metrics_scoped", func(*insightsv1.QueryRequest) {}, ""},
		{"valid_one_metric", metrics(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), ""},
		{"valid_with_filter_groups", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
			req.GetSpec().SetFilterGroupsOperator(commonv1.LogicalOperator_LOGICAL_OPERATOR_AND)
		}, ""},
		{"valid_rolling_prior", window(a, a.Add(7*day), a.Add(-7*day), a, dayG), ""},
		// A calendar month beside a longer prior month: February against January.
		{"valid_calendar_month_prior", window(
			time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), dayG), ""},
		// Today so far against yesterday up to the same time, leaving a gap between.
		{"valid_today_against_yesterday_so_far", window(
			a.Add(day), a.Add(day+9*time.Hour+17*time.Minute),
			a, a.Add(9*time.Hour+17*time.Minute), insightsv1.Granularity_GRANULARITY_HOUR), ""},
		{"valid_prior_96h_longer", window(a, a.Add(day), a.Add(-day-96*time.Hour), a, dayG), ""},
		{"valid_prior_370_days_back", window(a, a.Add(day), a.Add(-370*day), a.Add(-369*day), dayG), ""},

		{"no_session", func(req *insightsv1.QueryRequest) { req.GetSpec().ClearSession() }, "session_stats_metrics_required"},
		{"session_without_metrics", metrics(), "session_stats_metrics_required"},
		{"metric_set_too", func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)
		}, "session_stats_no_metric"},
		{"duplicate_metric", metrics(
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
		), "repeated.unique"},
		{"entry_listed", metrics(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_ENTRY), "enum.in"},
		{"exit_listed", metrics(insightsv1.SessionMetric_SESSION_METRIC_EXIT), "enum.in"},
		{"unspecified_listed", metrics(insightsv1.SessionMetric_SESSION_METRIC_UNSPECIFIED), "enum.in"},
		{"five_metrics", metrics(
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
			insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION,
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
		), "repeated.max_items"},
		{"breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$pathname")}.Build()})
		}, "session_stats_no_breakdowns"},
		{"events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()})
		}, "session_no_events"},
		{"metrics_on_trends", func(req *insightsv1.QueryRequest) {
			sessionTrends(req)
			req.GetSpec().GetSession().SetMetrics([]insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS})
		}, "session_metrics_only_for_session_stats"},
		{"metrics_on_segmentation", func(req *insightsv1.QueryRequest) {
			sessionTrends(req)
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
			req.GetSpec().GetSession().SetMetrics([]insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS})
		}, "session_metrics_only_for_session_stats"},
		{"comparison_on_trends", func(req *insightsv1.QueryRequest) {
			sessionTrends(req)
			req.SetComparisonTimeRange(statsRange(a.Add(-day), a))
		}, "comparison_requires_session_stats"},
		{"comparison_overlapping", window(a, a.Add(day), a.Add(-12*time.Hour), a.Add(12*time.Hour), dayG), "comparison_before_window"},
		{"comparison_97h_longer", window(a, a.Add(day), a.Add(-day-97*time.Hour), a, dayG), "comparison_length"},
		{"comparison_371_days_back", window(a, a.Add(day), a.Add(-371*day), a.Add(-370*day), dayG), "comparison_within_a_year"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := sessionStatsReq()
			c.mutate(req)
			err := protovalidate.Validate(req)
			if c.wantRule == "" {
				if err != nil {
					t.Fatalf("expected valid, got %v", err)
				}
				return
			}
			if !hasRule(err, c.wantRule) {
				t.Fatalf("expected rule %q, got %v", c.wantRule, err)
			}
		})
	}
}

func TestUsualRangeValidation(t *testing.T) {
	a := validQueryAnchor
	usual := func() *insightsv1.QueryRequest {
		req := validQueryRequest()
		req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE)
		req.SetTimeRange(statsRange(a, a.Add(15*time.Hour+20*time.Minute)))
		req.SetGranularity(insightsv1.Granularity_GRANULARITY_HOUR)
		return req
	}
	counts := func(agg insightsv1.AggregationType) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].SetAggregation(agg)
			req.GetSpec().GetEvents()[0].SetAggregationProperty("price")
		}
	}
	session := func(metric insightsv1.SessionMetric) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents(nil)
			req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
				Metric: metric.Enum(),
				Scope:  commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build())
		}
	}
	long := func(d time.Duration) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.SetTimeRange(statsRange(a, a.Add(d))) }
	}

	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"an event with no aggregation", func(*insightsv1.QueryRequest) {}, ""},
		{"an event's total", counts(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), ""},
		{"an event's visitors", counts(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), ""},
		{"sessions", session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), ""},
		{"filters", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"25 hours, a day the clocks go back", long(25 * time.Hour), ""},

		{"per user average", counts(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG), "usual_range_one_count"},
		{"a sum", counts(insightsv1.AggregationType_AGGREGATION_TYPE_SUM), "numeric_agg_only_trends_segmentation"},
		{"no event", func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(nil) }, "usual_range_one_count"},
		{"two events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), req.GetSpec().GetEvents()[0]))
		}, "usual_range_one_count"},
		{"bounce rate", session(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE), "usual_range_one_count"},
		{"a session with no metric", func(req *insightsv1.QueryRequest) {
			session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)(req)
			req.GetSpec().GetSession().ClearMetric()
		}, "session_metric_required"},
		{"a breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
		}, "usual_range_no_breakdowns"},
		{"a formula", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
		}, "formulas_only_trends"},
		{"a second over 25 hours", long(25*time.Hour + time.Second), "usual_range_hourly"},
		{"minutes", func(req *insightsv1.QueryRequest) {
			long(time.Hour)(req)
			req.SetGranularity(insightsv1.Granularity_GRANULARITY_MINUTE)
		}, "usual_range_hourly"},
		{"days", func(req *insightsv1.QueryRequest) {
			req.SetGranularity(insightsv1.Granularity_GRANULARITY_DAY)
		}, "usual_range_hourly"},
		{"a comparison", func(req *insightsv1.QueryRequest) {
			req.SetComparisonTimeRange(statsRange(a.Add(-24*time.Hour), a))
		}, "comparison_requires_session_stats"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := usual()
			c.mutate(req)
			err := protovalidate.Validate(req)
			if c.wantRule == "" {
				if err != nil {
					t.Fatalf("expected valid, got %v", err)
				}
				return
			}
			if !hasRule(err, c.wantRule) {
				t.Fatalf("expected rule %q, got %v", c.wantRule, err)
			}
		})
	}
}

func TestHowOftenValidation(t *testing.T) {
	a := validQueryAnchor
	aggregate := func(agg insightsv1.AggregationType, property string) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].SetAggregation(agg)
			req.GetSpec().GetEvents()[0].SetAggregationProperty(property)
		}
	}
	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"an event with no aggregation", func(*insightsv1.QueryRequest) {}, ""},
		{"how many times", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, ""), ""},
		{"what a property adds up to", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "price"), ""},
		{"filters", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"a year", func(req *insightsv1.QueryRequest) { req.SetTimeRange(statsRange(a, a.AddDate(1, 0, 0))) }, ""},

		{"a sum of nothing", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, ""), "property_required_for_numeric_agg"},
		{"visitors", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, ""), "how_often_one_event"},
		{"per user average", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), "how_often_one_event"},
		{"an average", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "price"), "how_often_one_event"},
		{"the highest", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_MAX, "price"), "how_often_one_event"},
		{"no event", func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(nil) }, "how_often_one_event"},
		{"two events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), req.GetSpec().GetEvents()[0]))
		}, "how_often_one_event"},
		{"a breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
		}, "how_often_no_breakdowns"},
		{"a formula", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
		}, "formulas_only_trends"},
		{"a comparison", func(req *insightsv1.QueryRequest) {
			req.SetComparisonTimeRange(statsRange(a.Add(-24*time.Hour), a))
		}, "comparison_requires_session_stats"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN)
			c.mutate(req)
			checkRule(t, protovalidate.Validate(req), c.wantRule)
		})
	}
}

func TestNestBreakdownsValidation(t *testing.T) {
	aggregate := func(agg insightsv1.AggregationType, property string) func(*insightsv1.InsightQuerySpec) {
		return func(spec *insightsv1.InsightQuerySpec) {
			spec.GetEvents()[0].SetAggregation(agg)
			spec.GetEvents()[0].SetAggregationProperty(property)
		}
	}
	by := func(limit int32, properties ...string) func(*insightsv1.InsightQuerySpec) {
		return func(spec *insightsv1.InsightQuerySpec) {
			spec.SetBreakdowns(splitBy(properties...))
			spec.SetBreakdownLimit(limit)
		}
	}
	sessions := func(metric insightsv1.SessionMetric, scope string) func(*insightsv1.InsightQuerySpec) {
		return func(spec *insightsv1.InsightQuerySpec) {
			spec.SetEvents(nil)
			spec.SetSession(insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build())
			if scope != "" {
				spec.GetSession().SetScope(commonv1.EventFilter_builder{Kind: proto.String(scope)}.Build())
			}
		}
	}
	howMany := insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	const rule = "nest_breakdowns_one_total"
	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.InsightQuerySpec)
		wantRule string
	}{
		{"an event with no aggregation", func(*insightsv1.InsightQuerySpec) {}, ""},
		{"how many events", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, ""), ""},
		{"what a property adds up to", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "price"), ""},
		{"events of every kind", func(spec *insightsv1.InsightQuerySpec) {
			spec.GetEvents()[0].GetEvent().ClearKind()
			spec.GetEvents()[0].SetCombineKinds(true)
		}, ""},
		{"events of every kind, with no filter in place of an empty one", func(spec *insightsv1.InsightQuerySpec) {
			spec.GetEvents()[0].ClearEvent()
			spec.GetEvents()[0].SetCombineKinds(true)
		}, ""},
		{"filters", func(spec *insightsv1.InsightQuerySpec) {
			spec.SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"five breakdowns", by(0, "$channel", "$utmCampaign", "$country", "$city", "$browser"), ""},
		// It counts as the most that so many breakdowns can have.
		{"the highest limit with five breakdowns", by(100, "$channel", "$utmCampaign", "$country", "$city", "$browser"), ""},
		{"how many sessions", sessions(howMany, ""), ""},
		{"how many sessions with an event", sessions(howMany, "purchase"), ""},

		{"a sum of nothing", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, ""), "property_required_for_numeric_agg"},
		{"visitors", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, ""), rule},
		{"per user average", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), rule},
		{"an average", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "price"), rule},
		{"no breakdown", by(0), rule},
		{"one breakdown", by(0, "$channel"), rule},
		{"a series per kind", func(spec *insightsv1.InsightQuerySpec) { spec.GetEvents()[0].GetEvent().ClearKind() }, rule},
		{"a series per kind, with no filter", func(spec *insightsv1.InsightQuerySpec) { spec.GetEvents()[0].ClearEvent() }, rule},
		{"no event", func(spec *insightsv1.InsightQuerySpec) { spec.SetEvents(nil) }, rule},
		{"two events", func(spec *insightsv1.InsightQuerySpec) {
			spec.SetEvents(append(spec.GetEvents(), spec.GetEvents()[0]))
		}, rule},
		{"a formula", func(spec *insightsv1.InsightQuerySpec) {
			spec.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
		}, rule},
		{"how long sessions are", sessions(insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION, ""), rule},
		{"the bounce rate", sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, ""), rule},
		{"events per session", sessions(insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION, ""), rule},
		{"where sessions begin", sessions(insightsv1.SessionMetric_SESSION_METRIC_ENTRY, ""), rule},
		{"where sessions end", sessions(insightsv1.SessionMetric_SESSION_METRIC_EXIT, ""), rule},
		{"sessions by one breakdown", func(spec *insightsv1.InsightQuerySpec) {
			sessions(howMany, "")(spec)
			spec.SetBreakdowns(splitBy("$channel"))
		}, rule},
		{"one number of sessions", func(spec *insightsv1.InsightQuerySpec) {
			sessions(howMany, "")(spec)
			spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
		}, rule},
		{"a funnel", func(spec *insightsv1.InsightQuerySpec) {
			spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL)
		}, rule},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			by(0, "$channel", "$utmCampaign")(req.GetSpec())
			req.GetSpec().SetNestBreakdowns(true)
			c.mutate(req.GetSpec())
			checkRule(t, protovalidate.Validate(req), c.wantRule)
		})
	}
}

func TestUsualRangeOfATrendValidation(t *testing.T) {
	type spec = insightsv1.InsightQuerySpec
	session := func(metric insightsv1.SessionMetric) func(*spec) {
		return func(s *spec) {
			s.SetEvents(nil)
			s.SetSession(insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build())
		}
	}
	// formulas gives s two events, both hidden, and formulas over them.
	formulas := func(s *spec, expressions ...string) {
		s.SetEvents(append(s.GetEvents(), proto.CloneOf(s.GetEvents()[0])))
		for _, e := range s.GetEvents() {
			e.SetHidden(true)
		}
		for _, expression := range expressions {
			s.SetFormulas(append(s.GetFormulas(), insightsv1.Formula_builder{Expression: proto.String(expression)}.Build()))
		}
	}
	const rule = "usual_range_one_line"
	for _, c := range []struct {
		name     string
		mutate   func(*spec)
		wantRule string
	}{
		{"an event", func(*spec) {}, ""},
		{"visitors", func(s *spec) {
			s.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
		}, ""},
		{"an average", func(s *spec) {
			s.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_AVG)
			s.GetEvents()[0].SetAggregationProperty("price")
		}, ""},
		{"filters", func(s *spec) { s.SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()}) }, ""},
		{"events of every kind in one line", func(s *spec) {
			s.GetEvents()[0].ClearEvent()
			s.GetEvents()[0].SetCombineKinds(true)
		}, ""},
		{"how many sessions", session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), ""},
		{"the bounce rate", session(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE), ""},
		{"a formula whose events are hidden", func(s *spec) { formulas(s, "B / A") }, ""},

		{"a line for each kind", func(s *spec) { s.GetEvents()[0].ClearEvent() }, rule},
		{"no event", func(s *spec) { s.SetEvents(nil) }, rule},
		{"two events", func(s *spec) { s.SetEvents(append(s.GetEvents(), s.GetEvents()[0])) }, rule},
		{"two formulas", func(s *spec) { formulas(s, "B / A", "A / B") }, rule},
		{"a formula beside an event", func(s *spec) {
			formulas(s, "B / A")
			s.GetEvents()[0].ClearHidden()
		}, rule},
		{"a formula with a line for each kind in it", func(s *spec) {
			formulas(s, "B / A")
			s.GetEvents()[1].ClearEvent()
		}, rule},
		{"a breakdown", func(s *spec) { s.SetBreakdowns(splitBy("$channel")) }, rule},
		{"sessions by a breakdown", func(s *spec) {
			session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)(s)
			s.SetBreakdowns(splitBy("$channel"))
		}, rule},
		{"one number", func(s *spec) { s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION) }, rule},
		{"a funnel", func(s *spec) { s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL) }, rule},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetIncludeUsualRange(true)
			c.mutate(req.GetSpec())
			checkRule(t, protovalidate.Validate(req), c.wantRule)
		})
	}
	// A board can switch a saved tile to any of them, and the tile has to go on.
	for _, g := range []insightsv1.Granularity{insightsv1.Granularity_GRANULARITY_MINUTE, insightsv1.Granularity_GRANULARITY_MONTH} {
		req := validQueryRequest()
		req.GetSpec().SetIncludeUsualRange(true)
		req.SetGranularity(g)
		if g == insightsv1.Granularity_GRANULARITY_MINUTE {
			req.GetTimeRange().SetTo(timestamppb.New(validQueryAnchor.Add(time.Hour)))
		}
		checkRule(t, protovalidate.Validate(req), "")
	}
}

// splitBy makes breakdowns by each of properties.
func splitBy(properties ...string) []*insightsv1.Breakdown {
	breakdowns := make([]*insightsv1.Breakdown, len(properties))
	for i, p := range properties {
		breakdowns[i] = insightsv1.Breakdown_builder{Property: proto.String(p)}.Build()
	}
	return breakdowns
}

func TestWeekdayHourValidation(t *testing.T) {
	a := validQueryAnchor
	aggregate := func(agg insightsv1.AggregationType, property string) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].SetAggregation(agg)
			req.GetSpec().GetEvents()[0].SetAggregationProperty(property)
		}
	}
	long := func(d time.Duration, granularity insightsv1.Granularity) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.SetTimeRange(statsRange(a, a.Add(d)))
			req.SetGranularity(granularity)
		}
	}
	const year = 365 * 24 * time.Hour
	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"an event with no aggregation", func(*insightsv1.QueryRequest) {}, ""},
		{"an event's total", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, ""), ""},
		{"an event's visitors", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, ""), ""},
		{"filters", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"a year", long(year, insightsv1.Granularity_GRANULARITY_DAY), ""},

		// A chart by month may show more, but each of these reads as many hours.
		{"more than a year by month", long(year+time.Second, insightsv1.Granularity_GRANULARITY_MONTH), "weekday_hour_max_range"},
		{"per user average", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), "weekday_hour_one_count"},
		{"a sum", aggregate(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "price"), "weekday_hour_one_count"},
		{"no event", func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(nil) }, "weekday_hour_one_count"},
		{"two events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), req.GetSpec().GetEvents()[0]))
		}, "weekday_hour_one_count"},
		{"a breakdown", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
		}, "weekday_hour_no_breakdowns"},
		{"a formula", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
		}, "formulas_only_trends"},
		{"a comparison", func(req *insightsv1.QueryRequest) {
			req.SetComparisonTimeRange(statsRange(a.Add(-24*time.Hour), a))
		}, "comparison_requires_session_stats"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR)
			c.mutate(req)
			checkRule(t, protovalidate.Validate(req), c.wantRule)
		})
	}
}

func TestNewAndLostValidation(t *testing.T) {
	by := func(granularity insightsv1.Granularity) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.SetGranularity(granularity) }
	}
	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"one event", func(*insightsv1.QueryRequest) {}, ""},
		{"any event", func(req *insightsv1.QueryRequest) { req.GetSpec().GetEvents()[0].GetEvent().ClearKind() }, ""},
		{"filters", func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("via", "email")})
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"with bots", func(req *insightsv1.QueryRequest) { req.GetSpec().SetIncludeBots(true) }, ""},
		{"by day", by(insightsv1.Granularity_GRANULARITY_DAY), ""},
		{"by week", by(insightsv1.Granularity_GRANULARITY_WEEK), ""},
		{"by month", by(insightsv1.Granularity_GRANULARITY_MONTH), ""},

		{"by the hour", by(insightsv1.Granularity_GRANULARITY_HOUR), "new_and_lost_granularity"},
		{"by the minute", by(insightsv1.Granularity_GRANULARITY_MINUTE), "new_and_lost_granularity"},
		{"no event", func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(nil) }, "new_and_lost_one_event"},
		{"two events", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetEvents(append(req.GetSpec().GetEvents(), req.GetSpec().GetEvents()[0]))
		}, "new_and_lost_one_event"},
		{"a breakdown", func(req *insightsv1.QueryRequest) { req.GetSpec().SetBreakdowns(splitBy("$country")) }, "new_and_lost_no_breakdowns"},
		// They get a new id every day, so all of them would be new, and lost a day later.
		{"with cookieless visitors", func(req *insightsv1.QueryRequest) { req.GetSpec().SetIncludeCookieless(true) }, "new_and_lost_no_cookieless"},
		{"a comparison", func(req *insightsv1.QueryRequest) {
			req.SetComparisonTimeRange(statsRange(validQueryAnchor.Add(-24*time.Hour), validQueryAnchor))
		}, "comparison_requires_session_stats"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST)
			c.mutate(req)
			checkRule(t, protovalidate.Validate(req), c.wantRule)
		})
	}
}

// A filter by where a session began or ended stands in filter_groups, and nowhere else in a question.
func TestSessionSourceValidation(t *testing.T) {
	const own = "event_filter.not_of_session"
	for _, source := range []commonv1.PropertySource{
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY, commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT,
	} {
		began := commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(), Source: source.Enum(),
		}.Build()
		event := commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: []*commonv1.PropertyFilter{began}}.Build()
		ask := func(change func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
			req := validQueryRequest()
			change(req.GetSpec())
			return req
		}
		flow := func(f insightsv1.UserFlowQuery_builder) *insightsv1.QueryRequest {
			req := validUserFlowQueryRequest()
			req.GetSpec().SetUserFlow(f.Build())
			return req
		}
		for _, tc := range []struct {
			name string
			msg  proto.Message
			want string
		}{
			{"filter_groups", ask(func(spec *insightsv1.InsightQuerySpec) {
				spec.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{began}}.Build()})
			}), ""},
			{"filter_groups of SegmentUsers", insightsv1.SegmentUsersRequest_builder{
				Events:       validQueryRequest().GetSpec().GetEvents(),
				TimeRange:    validQueryRequest().GetTimeRange(),
				FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{began}}.Build()},
			}.Build(), ""},
			{"an event of a chart", ask(func(spec *insightsv1.InsightQuerySpec) { spec.GetEvents()[0].SetEvent(event) }), own},
			{"the sessions of a tile", ask(func(spec *insightsv1.InsightQuerySpec) {
				spec.SetEvents(nil)
				spec.SetSession(insightsv1.SessionQuery_builder{
					Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(), Scope: event,
				}.Build())
			}), own},
			{"the picked event of a flow", flow(insightsv1.UserFlowQuery_builder{After: event}), own},
			{"the event a flow ends at", flow(insightsv1.UserFlowQuery_builder{Before: event}), own},
			{"the events of a flow", flow(insightsv1.UserFlowQuery_builder{Scope: event}), own},
		} {
			t.Run(tc.name+"/"+source.String(), func(t *testing.T) { checkRule(t, protovalidate.Validate(tc.msg), tc.want) })
		}
	}
}

// checkRule fails t unless err is a violation of rule, or no error where rule is empty.
func checkRule(t *testing.T, err error, rule string) {
	t.Helper()
	switch {
	case rule == "" && err != nil:
		t.Fatalf("expected valid, got %v", err)
	case rule != "" && !hasRule(err, rule):
		t.Fatalf("expected rule %q, got %v", rule, err)
	}
}

func TestRetentionMeasureValidation(t *testing.T) {
	const (
		none   = insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED
		total  = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		unique = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
		sum    = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		minute = insightsv1.Granularity_GRANULARITY_MINUTE
	)
	event := func(kind string, agg insightsv1.AggregationType, property string) *insightsv1.EventQuery {
		return insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(), Aggregation: agg.Enum(), AggregationProperty: proto.String(property),
		}.Build()
	}
	signUp, purchase := event("signup", none, ""), event("purchase", sum, "amount")
	filtered := func(e *insightsv1.EventQuery) *insightsv1.EventQuery {
		e.GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("currency"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("USD"),
		}.Build()})
		return e
	}
	events := func(events ...*insightsv1.EventQuery) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(events) }
	}
	as := func(m insightsv1.RetentionMeasure) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.GetSpec().SetRetentionMeasure(m) }
	}
	each := func(mutate ...func(*insightsv1.QueryRequest)) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			for _, m := range mutate {
				m(req)
			}
		}
	}
	noMeasure, cameBack := as(insightsv1.RetentionMeasure_RETENTION_MEASURE_UNSPECIFIED), as(insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK)
	by := func(g insightsv1.Granularity) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			req.SetTimeRange(statsRange(validQueryAnchor, validQueryAnchor.Add(6*time.Hour)))
			req.SetGranularity(g)
		}
	}
	perConverted := as(insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON)
	onOrAfter := as(insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER)
	join := func(j insightsv1.RetentionJoin) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) { req.GetSpec().SetRetentionJoin(j) }
	}
	firstEver := join(insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER)
	by24Hours := func(req *insightsv1.QueryRequest) { req.GetSpec().SetRetentionRollingDays(true) }
	// onDays asks for ranges of days, by the first and the last of each in turn.
	onDays := func(days ...int32) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			var ranges []*insightsv1.RetentionDayRange
			for r := range slices.Chunk(days, 2) {
				ranges = append(ranges, insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(r[0]), LastDay: proto.Int32(r[1])}.Build())
			}
			req.GetSpec().SetRetentionDayRanges(ranges)
		}
	}
	// spend sets what ad_spend events add up in amount, after change has changed it.
	spend := func(change func(*insightsv1.RetentionSpend)) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			s := insightsv1.RetentionSpend_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("ad_spend")}.Build(), AmountProperty: proto.String("amount"),
			}.Build()
			change(s)
			req.GetSpec().SetRetentionSpend(s)
		}
	}
	onSpend := func(change func(*insightsv1.RetentionSpend)) func(*insightsv1.QueryRequest) {
		return each(as(insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND), spend(change))
	}
	unchanged := func(*insightsv1.RetentionSpend) {}
	byCampaign := func(properties ...string) func(*insightsv1.QueryRequest) {
		return each(onSpend(func(s *insightsv1.RetentionSpend) { s.SetBreakdownProperties(properties) }), func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$utmCampaign")}.Build()})
		})
	}

	for _, c := range []struct {
		name     string
		mutate   func(*insightsv1.QueryRequest)
		wantRule string
	}{
		{"what people spend", func(*insightsv1.QueryRequest) {}, ""},
		{"how often they buy", events(signUp, event("purchase", total, "")), ""},
		{"how often, by default", events(signUp, event("purchase", none, "")), ""},
		{"how many have bought something", events(signUp, event("purchase", unique, "")), ""},
		{"one event in both places", events(event("purchase", none, ""), event("purchase", total, "")), ""},
		{"the first event's total", events(event("signup", total, ""), purchase), ""},
		{"by filters alone", events(filtered(event("", none, "")), filtered(event("", sum, "amount"))), ""},
		{"by hour", by(insightsv1.Granularity_GRANULARITY_HOUR), ""},
		{"by day", by(insightsv1.Granularity_GRANULARITY_DAY), ""},
		{"by week", by(insightsv1.Granularity_GRANULARITY_WEEK), ""},
		{"by month", by(insightsv1.Granularity_GRANULARITY_MONTH), ""},
		{"a breakdown and filters", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}, ""},
		{"in total", as(insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL), ""},
		{"who came back", each(cameBack, events(signUp, event("purchase", total, ""))), ""},
		// As the app and the tiles saved before retention had a measure ask it.
		{"who came back, by default", each(noMeasure, events(event("signup", total, ""), event("purchase", total, ""))), ""},
		{"who came back, with an aggregation nobody reads", each(noMeasure, events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""))), ""},
		{"who came back to one event, by minute", each(cameBack, events(signUp), by(minute)), ""},
		{"who came back to one event, by minute, by default", each(noMeasure, events(signUp), by(minute)), ""},
		{"what somebody who pays spends", perConverted, ""},
		{"how often somebody buys who does at all", each(perConverted, events(signUp, event("purchase", total, ""))), ""},
		{"how often somebody buys who does at all, by default", each(perConverted, events(signUp, event("purchase", none, ""))), ""},
		{"who came back on a day or after it", each(onOrAfter, events(signUp, event("purchase", total, ""))), ""},
		{"who came back on a day or after it, with an aggregation nobody reads", each(onOrAfter, events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""))), ""},
		{"who did the only event on a day or after it, by filters alone", each(onOrAfter, events(filtered(event("", none, "")))), ""},
		{"what people spend since the first time ever", firstEver, ""},
		{"who came back since the first time ever, by minute", each(cameBack, firstEver, events(signUp), by(minute)), ""},
		{"what people spend since the first time in the range", join(insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_IN_RANGE), ""},
		{"who came back in each 24 hours", each(cameBack, events(signUp), by24Hours), ""},
		{"what people spend by the end of each 24 hours", by24Hours, ""},
		{"who came back in some 24 hours or after them", each(onOrAfter, events(signUp), by24Hours), ""},
		{"what people spend on some days", onDays(0, 0, 1, 7), ""},
		{"who came back on days that end with the same one, by week", each(cameBack, events(signUp), onDays(0, 7, 4, 7), by(insightsv1.Granularity_GRANULARITY_WEEK)), ""},
		{"who came back on some days, by month", each(noMeasure, events(signUp), onDays(0, 730), by(insightsv1.Granularity_GRANULARITY_MONTH)), ""},
		{"some 24-hour days, by week", each(by24Hours, onDays(1, 3), by(insightsv1.Granularity_GRANULARITY_WEEK)), ""},
		{"20 ranges of days", onDays(slices.Repeat([]int32{0, 1}, 20)...), ""},
		{"return on spend", onSpend(unchanged), ""},
		{"return on spend, by filters alone", onSpend(func(s *insightsv1.RetentionSpend) { s.SetEvent(filtered(event("", none, "")).GetEvent()) }), ""},
		{"return on spend by campaign", byCampaign("campaign_id"), ""},

		{"a measure there isn't", as(99), "enum.defined_only"},
		{"trends in total", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
			req.GetSpec().SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL)
		}, "retention_measure_only_retention"},
		{"a sum of who came back", cameBack, "retention_sum_needs_measure"},
		{"a sum without a measure", noMeasure, "retention_sum_needs_measure"},
		{"no event", events(), "retention_adds_up_two_events"},
		{"one event", events(signUp), "retention_adds_up_two_events"},
		{"a third event", events(signUp, purchase, purchase), "retention_max_events"},
		{"any event as the first", events(event("", none, ""), purchase), "retention_adds_up_two_events"},
		{"any event as the second", events(signUp, event("", sum, "amount")), "retention_adds_up_two_events"},
		{"an average", events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "amount")), "numeric_agg_only_trends_segmentation"},
		{"the lowest", events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_MIN, "amount")), "numeric_agg_only_trends_segmentation"},
		{"the highest", events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_MAX, "amount")), "numeric_agg_only_trends_segmentation"},
		{"per person who does it", events(signUp, event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, "")), "retention_adds_up_two_events"},
		{"a sum of the first event", events(event("signup", sum, "amount"), purchase), "numeric_agg_only_trends_segmentation"},
		{"a sum of the only event", events(purchase), "numeric_agg_only_trends_segmentation"},
		{"no amount", events(signUp, event("purchase", sum, "")), "property_required_for_numeric_agg"},
		{"by minute", by(minute), "retention_adds_up_not_by_minute"},
		{"how often, by minute", each(events(signUp, event("purchase", total, "")), by(minute)), "retention_adds_up_not_by_minute"},
		{"the share of buyers who have bought something", each(perConverted, events(signUp, event("purchase", unique, ""))), "retention_per_converted_person_not_unique"},
		{"what somebody who does the only event has done", each(perConverted, events(signUp)), "retention_adds_up_two_events"},
		{"what somebody who pays spends, by minute", each(perConverted, by(minute)), "retention_adds_up_not_by_minute"},
		{"a sum of who came back on a day or after it", onOrAfter, "retention_sum_needs_measure"},
		{"who came back on a day or after it, to any event", each(onOrAfter, events(signUp, event("", none, ""))), "retention_kind_or_filter"},
		{"who did any event on a day or after it", each(onOrAfter, events(event("", none, ""))), "retention_kind_or_filter"},
		{"who came back on a minute or after it", each(onOrAfter, events(signUp), by(minute)), "retention_adds_up_not_by_minute"},
		{"a way to join there isn't", join(99), "enum.defined_only"},
		{"trends since the first time ever", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
			req.GetSpec().ClearRetentionMeasure()
			firstEver(req)
		}, "retention_join_only_retention"},
		{"who came back since any first event ever", each(cameBack, firstEver, events(event("", none, ""))), "retention_kind_or_filter"},
		{"trends by 24 hours", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
			req.GetSpec().ClearRetentionMeasure()
			by24Hours(req)
		}, "retention_days_only_retention"},
		{"trends on some days", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
			req.GetSpec().ClearRetentionMeasure()
			onDays(1, 3)(req)
		}, "retention_days_only_retention"},
		{"who did anything in each 24 hours", each(cameBack, events(event("", none, "")), by24Hours), "retention_kind_or_filter"},
		{"who did anything on some days", each(cameBack, events(event("", none, "")), onDays(1, 3)), "retention_kind_or_filter"},
		{"who came back on some days or after them", each(onOrAfter, events(signUp), onDays(1, 3)), "retention_on_or_after_no_day_ranges"},
		{"24 hours, by hour", each(by24Hours, by(insightsv1.Granularity_GRANULARITY_HOUR)), "retention_days_granularity"},
		{"24 hours, by week", each(by24Hours, by(insightsv1.Granularity_GRANULARITY_WEEK)), "retention_days_granularity"},
		{"who came back in each 24 hours, by minute", each(cameBack, events(signUp), by24Hours, by(minute)), "retention_days_granularity"},
		{"some days, by hour", each(onDays(1, 3), by(insightsv1.Granularity_GRANULARITY_HOUR)), "retention_days_granularity"},
		{"some 24-hour days, by hour", each(by24Hours, onDays(1, 3), by(insightsv1.Granularity_GRANULARITY_HOUR)), "retention_days_granularity"},
		{"days before they joined", onDays(-1, 3), "int32.gte"},
		{"days after two years", onDays(0, 731), "int32.lte"},
		{"days that end before they start", onDays(3, 1), "retention_day_range.order"},
		{"days in another order", onDays(4, 7, 1, 3), "retention_day_ranges_order"},
		{"days of which the last is in another order", onDays(append(slices.Repeat([]int32{0, 1}, 19), 0, 0)...), "retention_day_ranges_order"},
		{"21 ranges of days", onDays(slices.Repeat([]int32{0, 1}, 21)...), "repeated.max_items"},
		{"return on spend without the spend", as(insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND), "retention_spend_with_return_on_spend"},
		{"spend per person", spend(unchanged), "retention_spend_with_return_on_spend"},
		{"spend in trends", func(req *insightsv1.QueryRequest) {
			spend(unchanged)(req)
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
			req.GetSpec().ClearRetentionMeasure()
		}, "retention_spend_with_return_on_spend"},
		{"the number of purchases by spend", each(onSpend(unchanged), events(signUp, event("purchase", total, ""))), "retention_return_on_spend_sum"},
		{"return on spend by minute", each(onSpend(unchanged), by(minute)), "retention_adds_up_not_by_minute"},
		{"spend that is no event", onSpend((*insightsv1.RetentionSpend).ClearEvent), "required"},
		{"spend that is any event", onSpend(func(s *insightsv1.RetentionSpend) { s.GetEvent().ClearKind() }), "retention_spend.event_required"},
		{"spend of people on a plan", onSpend(func(s *insightsv1.RetentionSpend) {
			s.SetEvent(filtered(event("ad_spend", none, "")).GetEvent())
			s.GetEvent().GetFilters()[0].SetSource(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)
		}), "retention_spend.event_not_profile"},
		{"spend without an amount", onSpend((*insightsv1.RetentionSpend).ClearAmountProperty), "required"},
		{"an amount whose name ends the text", onSpend(func(s *insightsv1.RetentionSpend) { s.SetAmountProperty("a']") }), "string.pattern"},
		{"a campaign whose name ends the text", byCampaign("a']"), "string.pattern"},
		{"a breakdown the spend has no name for", byCampaign(), "retention_spend_breakdown_properties"},
		{"two names for one breakdown", byCampaign("campaign", "source"), "retention_spend_breakdown_properties"},
		{"a name without a breakdown", onSpend(func(s *insightsv1.RetentionSpend) { s.SetBreakdownProperties([]string{"campaign"}) }), "retention_spend_breakdown_properties"},
		{"a session", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build())
		}, "session_only_trends_segmentation"},
		{"a formula", func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
		}, "formulas_only_trends"},
		{"a comparison", func(req *insightsv1.QueryRequest) {
			req.SetComparisonTimeRange(statsRange(validQueryAnchor.Add(-24*time.Hour), validQueryAnchor))
		}, "comparison_requires_session_stats"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := validQueryRequest()
			req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_RETENTION)
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{signUp, purchase})
			req.GetSpec().SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON)
			c.mutate(req)
			err := protovalidate.Validate(req)
			if c.wantRule == "" {
				if err != nil {
					t.Fatalf("expected valid, got %v", err)
				}
				return
			}
			if !hasRule(err, c.wantRule) {
				t.Fatalf("expected rule %q, got %v", c.wantRule, err)
			}
		})
	}
}

// TestSessionValidation_AppRequestShapes builds every session request the
// dashboard app sends today (pug-sh/app at 5923f44, src/pages/routegen/overview/)
// and checks each still validates. Every spec carries include_cookieless
// (trafficQuery, traffic-queries.ts:137-138; visitsQuery, crawler-queries.ts:129-132)
// and filter_groups_operator AND, with one AND group only while filters are active
// (filterGroupFields, traffic-filters.ts:113-116).
func TestSessionValidation_AppRequestShapes(t *testing.T) {
	type shape struct {
		name string
		req  *insightsv1.QueryRequest
	}
	build := func(insightType insightsv1.InsightType, session *insightsv1.SessionQuery, groups []*insightsv1.FilterGroup, breakdown string) *insightsv1.QueryRequest {
		req := validQueryRequest()
		spec := insightsv1.InsightQuerySpec_builder{
			InsightType:          insightType.Enum(),
			Session:              session,
			FilterGroups:         groups,
			FilterGroupsOperator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
			IncludeCookieless:    proto.Bool(true),
		}.Build()
		if breakdown != "" {
			spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String(breakdown)}.Build()})
			spec.SetBreakdownLimit(50) // DEFAULT_BREAKDOWN_LIMIT, traffic-queries.ts:156; PAGE_LIMIT, crawler-queries.ts:38
		}
		req.SetSpec(spec)
		return req
	}
	session := func(metric insightsv1.SessionMetric, navEvent string) *insightsv1.SessionQuery {
		return insightsv1.SessionQuery_builder{
			Metric: metric.Enum(),
			Scope:  commonv1.EventFilter_builder{Kind: proto.String(navEvent)}.Build(),
		}.Build()
	}
	// fromAi, crawler-queries.ts:119-127, with values from ai-referrers.ts.
	fromAi := insightsv1.FilterGroup_builder{
		Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_OR.Enum(),
		Filters: []*commonv1.PropertyFilter{
			commonv1.PropertyFilter_builder{
				Property: proto.String("$channel"), Source: commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("AI Assistants"),
			}.Build(),
			commonv1.PropertyFilter_builder{
				Property: proto.String("$referrerDomain"), Source: commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: []string{"chatgpt.com", "perplexity.ai", "gemini.google.com"},
			}.Build(),
			commonv1.PropertyFilter_builder{
				Property: proto.String("$utmSource"), Source: commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: []string{"chatgpt", "ChatGPT", "chatgpt.com"},
			}.Build(),
		},
	}.Build()

	var shapes []shape
	types := []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, insightsv1.InsightType_INSIGHT_TYPE_TRENDS}
	filterSets := map[string][]*insightsv1.FilterGroup{"unfiltered": nil, "filtered": {countryIsUS()}}
	// Stat tiles (SEGMENTATION) and the chart (TRENDS): buildTrafficStatQuery,
	// traffic-queries.ts:142-152; the session measure, traffic-queries.ts:126-133;
	// the four session stats, traffic-queries.ts:77-104.
	for _, typ := range types {
		for _, metric := range []insightsv1.SessionMetric{
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
			insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION,
			insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
			insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
		} {
			for fname, groups := range filterSets {
				shapes = append(shapes, shape{
					fmt.Sprintf("traffic_stat_%s_%s_%s", typ, metric, fname),
					build(typ, session(metric, "page_view"), groups, ""),
				})
			}
		}
	}
	// Entry and exit tabs: buildSessionBreakdownQuery, traffic-queries.ts:194-206,
	// by $pathname on web and screenName on mobile (traffic-panels.ts:14-31).
	for _, metric := range []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_ENTRY, insightsv1.SessionMetric_SESSION_METRIC_EXIT} {
		for nav, property := range map[string]string{"page_view": "$pathname", "screen_view": "screenName"} {
			for fname, groups := range filterSets {
				shapes = append(shapes, shape{
					fmt.Sprintf("traffic_%s_by_%s_%s", metric, property, fname),
					build(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, session(metric, nav), groups, property),
				})
			}
		}
	}
	// Visits from AI: buildAiVisitsQuery, crawler-queries.ts:134-138.
	for _, typ := range types {
		shapes = append(shapes, shape{
			fmt.Sprintf("ai_visits_%s", typ),
			build(typ, session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, "page_view"), []*insightsv1.FilterGroup{fromAi}, ""),
		})
	}
	// Visits from AI by where they started: buildAiVisitsBreakdownQuery, crawler-queries.ts:141-147.
	for _, property := range []string{"$referrerDomain", "$pathname"} {
		shapes = append(shapes, shape{
			"ai_visits_entry_by_" + property,
			build(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, session(insightsv1.SessionMetric_SESSION_METRIC_ENTRY, "page_view"), []*insightsv1.FilterGroup{fromAi}, property),
		})
	}

	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			if err := protovalidate.Validate(s.req); err != nil {
				t.Fatalf("the app sends this request today; validation refused it: %v", err)
			}
		})
	}
}

// TestSessionValidation_StillRefused pins that moving session.metric's required
// into a spec rule, and admitting session stats, refuses everything it refused before.
func TestSessionValidation_StillRefused(t *testing.T) {
	sessionReq := func(typ insightsv1.InsightType, metric *insightsv1.SessionMetric) *insightsv1.QueryRequest {
		req := validQueryRequest()
		req.GetSpec().SetInsightType(typ)
		req.GetSpec().SetEvents(nil)
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: metric}.Build())
		return req
	}
	sessions := insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()
	trends := insightsv1.InsightType_INSIGHT_TYPE_TRENDS
	segmentation := insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION

	cases := []struct {
		name     string
		req      *insightsv1.QueryRequest
		wantRule string
	}{
		{"trends_without_metric", sessionReq(trends, nil), "session_metric_required"},
		{"segmentation_without_metric", sessionReq(segmentation, nil), "session_metric_required"},
		{"metric_set_to_unspecified", sessionReq(trends, insightsv1.SessionMetric_SESSION_METRIC_UNSPECIFIED.Enum()), "enum.not_in"},
		{"metric_undefined", sessionReq(trends, insightsv1.SessionMetric(99).Enum()), "enum.defined_only"},
		{"entry_without_breakdown", sessionReq(trends, insightsv1.SessionMetric_SESSION_METRIC_ENTRY.Enum()), "session_page_metrics_require_trends_breakdown"},
		{"session_with_events", func() *insightsv1.QueryRequest {
			req := sessionReq(trends, sessions)
			req.GetSpec().SetEvents([]*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()})
			return req
		}(), "session_no_events"},
	}
	for _, typ := range []insightsv1.InsightType{
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
		insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_TOP_K,
		insightsv1.InsightType_INSIGHT_TYPE_MAP,
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN,
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR,
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST,
	} {
		cases = append(cases, struct {
			name     string
			req      *insightsv1.QueryRequest
			wantRule string
		}{"session_on_" + typ.String(), sessionReq(typ, sessions), "session_only_trends_segmentation"})
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := protovalidate.Validate(c.req); !hasRule(err, c.wantRule) {
				t.Fatalf("expected rule %q, got %v", c.wantRule, err)
			}
		})
	}
}
