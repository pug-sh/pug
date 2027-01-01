package insights_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// A saved event stands for nothing until the server fills it in. A query with one that isn't would count no event, or every
// one, so it fails instead, whichever query it is.
func TestSavedEventThatIsNotFilledIn(t *testing.T) {
	saved := funnelStep(signedUpKind)
	view := funnelStep("page_view")
	everyKind := insightsv1.EventQuery_builder{Event: &commonv1.EventFilter{}}.Build()
	allKinds := insightsv1.EventQuery_builder{Event: &commonv1.EventFilter{}, CombineKinds: proto.Bool(true)}.Build()
	const (
		trends       = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
		segmentation = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION
		retention    = insightsv1.InsightType_INSIGHT_TYPE_RETENTION
		sum          = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		median       = insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE
	)
	of := func(insight insightsv1.InsightType, events ...*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: insight.Enum(), Events: events}.Build()
	}
	with := func(spec *insightsv1.InsightQuerySpec, change func(*insightsv1.InsightQuerySpec)) *insightsv1.InsightQuerySpec {
		change(spec)
		return spec
	}
	perPerson := func(s *insightsv1.InsightQuerySpec) {
		s.SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON)
	}
	timed := func(s *insightsv1.InsightQuerySpec) { s.SetIncludeStepTiming(true) }
	overTime := func(s *insightsv1.InsightQuerySpec) { s.SetIncludePoints(true) }
	tries := func(s *insightsv1.InsightQuerySpec) { s.SetSameProperties([]string{"attempt_id"}) }
	session := func(metric insightsv1.SessionMetric) *insightsv1.SessionQuery {
		return insightsv1.SessionQuery_builder{Metric: metric.Enum(), Scope: saved.GetEvent()}.Build()
	}
	flow := func(query *insightsv1.UserFlowQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: query}.Build()
	}
	topK := func(dimension insightsv1.TopKQuery_Dimension, property string) *insightsv1.InsightQuerySpec {
		tk := insightsv1.TopKQuery_builder{Dimension: dimension.Enum(), Scope: saved.GetEvent()}.Build()
		if property != "" {
			tk.SetProperty(property)
		}
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: tk}.Build()
	}

	now := utc(3, 20, 0, 0)
	e := insights.NewExecutor(insightstest.Empty{}, insights.WithRollup30m(true))
	for _, tc := range []struct {
		name string
		spec *insightsv1.InsightQuerySpec
	}{
		{"trends", of(trends, saved)},
		{"trends of two events", of(trends, view, saved)},
		{"trends beside each kind", of(trends, everyKind, saved)},
		{"trends beside all kinds", of(trends, allKinds, saved)},
		{"trends with a median", of(trends, view, measured(funnelStep(signedUpKind), median, "amount"))},
		{"nested totals", with(of(trends, saved), func(s *insightsv1.InsightQuerySpec) {
			s.SetBreakdowns(splitBy("plan", "size"))
			s.SetNestBreakdowns(true)
		})},
		{"trends with their usual range", with(of(trends, saved), func(s *insightsv1.InsightQuerySpec) { s.SetIncludeUsualRange(true) })},
		{"trends of sessions", insightsv1.InsightQuerySpec_builder{InsightType: trends.Enum(), Session: session(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)}.Build()},
		{"a rate of sessions", insightsv1.InsightQuerySpec_builder{InsightType: trends.Enum(), Session: session(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE)}.Build()},
		{"one number", of(segmentation, saved)},
		{"one number of two events", of(segmentation, view, saved)},
		{"one number, a median", of(segmentation, measured(funnelStep(signedUpKind), median, "amount"))},
		{"a funnel", of(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, view, saved)},
		{"a funnel with times", with(of(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, view, saved), timed)},
		{"a funnel over time", with(of(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, view, saved), overTime)},
		{"a funnel of tries", with(of(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, saved, view), tries)},
		{"a funnel split by its values", with(of(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, view, saved, view), func(s *insightsv1.InsightQuerySpec) {
			s.SetBreakdowns(splitBy("plan"))
			s.SetBreakdownStep(2)
		})},
		{"retention, joining", of(retention, saved)},
		{"retention, coming back", of(retention, view, saved)},
		{"retention that adds up, joining", with(of(retention, saved, measured(funnelStep("purchase"), sum, "amount")), perPerson)},
		{"retention that adds up", with(of(retention, view, measured(funnelStep(signedUpKind), sum, "amount")), perPerson)},
		{"retention against spend", with(of(retention, view, measured(funnelStep("purchase"), sum, "amount")), func(s *insightsv1.InsightQuerySpec) {
			s.SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND)
			s.SetRetentionSpend(insightsv1.RetentionSpend_builder{Event: saved.GetEvent(), AmountProperty: proto.String("cost")}.Build())
		})},
		{"retention from the first time ever", with(of(retention, saved, view), func(s *insightsv1.InsightQuerySpec) {
			s.SetRetentionJoin(insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER)
		})},
		{"how often", of(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, saved)},
		{"weekday and hour", of(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR, saved)},
		{"new and lost", of(insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST, saved)},
		{"a user flow", flow(insightsv1.UserFlowQuery_builder{Scope: saved.GetEvent()}.Build())},
		{"what people do after it", flow(insightsv1.UserFlowQuery_builder{After: saved.GetEvent()}.Build())},
		{"what they do before it", flow(insightsv1.UserFlowQuery_builder{Before: saved.GetEvent()}.Build())},
		{"what they do on the way to it", flow(insightsv1.UserFlowQuery_builder{After: view.GetEvent(), Before: saved.GetEvent()}.Build())},
		{"a map", insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(), Map: insightsv1.MapQuery_builder{Scope: saved.GetEvent()}.Build(),
		}.Build()},
		{"the top kinds", topK(insightsv1.TopKQuery_DIMENSION_EVENT_KIND, "")},
		{"the top pages", topK(insightsv1.TopKQuery_DIMENSION_PROPERTY, "$pathname")},
		{"the top people", topK(insightsv1.TopKQuery_DIMENSION_USER, "")},
		{"a usual range", of(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE, saved)},
		{"session stats", insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
			Session: insightsv1.SessionQuery_builder{
				Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS}, Scope: saved.GetEvent(),
			}.Build(),
		}.Build()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// By day the daily rollup would answer, over a few hours of today the 30-minute one, and by minute none.
			for name, window := range map[string]*insightsv1.QueryRequest{
				"14 days": insightsv1.QueryRequest_builder{
					TimeRange: statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				}.Build(),
				"a day by hour": insightsv1.QueryRequest_builder{
					TimeRange: statsRange(now.Add(-24*time.Hour), now), Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
				}.Build(),
				"an hour": insightsv1.QueryRequest_builder{
					TimeRange: statsRange(now.Add(-time.Hour), now), Granularity: insightsv1.Granularity_GRANULARITY_MINUTE.Enum(),
				}.Build(),
			} {
				window.SetSpec(tc.spec)
				_, err := insights.ExecuteQuery(t.Context(), e, "acme", window, now)
				if err == nil || !strings.Contains(err.Error(), "saved event") {
					t.Errorf("%s: %v, want an error about the saved event", name, err)
				}
			}
		})
	}

	t.Run("a list of people", func(t *testing.T) {
		if _, _, err := insights.BuildSegmentUsersQuery(insightsv1.SegmentUsersRequest_builder{
			TimeRange: statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)), Events: []*insightsv1.EventQuery{saved},
		}.Build(), "acme"); err == nil {
			t.Error("no error")
		}
	})
	t.Run("a list of a funnel's people", func(t *testing.T) {
		if _, err := e.FunnelPeople("acme", funnelReq(0, view, saved), insights.FunnelAt{}, now); err == nil {
			t.Error("no error")
		}
	})
	t.Run("a day to explain", func(t *testing.T) {
		req, day := insightsv1.QueryRequest_builder{Spec: of(trends, saved)}.Build(), insights.TimeWindow{From: utc(3, 10, 0, 0), To: utc(3, 11, 0, 0)}
		if _, err := e.CountWindows(t.Context(), "acme", req, nil, []insights.TimeWindow{day}, now); err == nil {
			t.Error("its count: no error")
		}
		if _, _, _, err := e.UsualOfWindow(t.Context(), "acme", req, nil, day, now); err == nil {
			t.Error("its usual range: no error")
		}
	})
	t.Run("one within another", func(t *testing.T) {
		nested := signedUp()
		nested.SetOneOf(append(nested.GetOneOf(), saved.GetEvent()))
		if _, err := insights.ExecuteQuery(t.Context(), e, "acme", insightsv1.QueryRequest_builder{
			Spec: of(trends, nested), TimeRange: statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		}.Build(), now); err == nil {
			t.Error("no error")
		}
	})
}
