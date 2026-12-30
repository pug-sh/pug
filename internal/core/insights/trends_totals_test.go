package insights_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func breakdownsBy(properties ...string) []*insightsv1.Breakdown {
	out := make([]*insightsv1.Breakdown, len(properties))
	for i, p := range properties {
		out[i] = insightsv1.Breakdown_builder{Property: proto.String(p)}.Build()
	}
	return out
}

// The points, "$others" and the totals of a chart come from one read of events, however many statistics it has and
// whatever is beside them.
func TestTotalsReadEventsOnce(t *testing.T) {
	byPlan := func(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
		req.GetSpec().SetBreakdowns(breakdownsBy("plan"))
		return req
	}
	median, anyMedian := percentile("purchase", 50), percentile("", 50)
	bounces := trendsChart(nil, nil)
	bounces.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: mBounce.Enum()}.Build())
	for name, req := range map[string]*insightsv1.QueryRequest{
		"a median":                          trendsChart([]*insightsv1.EventQuery{median}, nil),
		"by plan":                           byPlan(trendsChart([]*insightsv1.EventQuery{median}, nil)),
		"of events of any kind":             byPlan(trendsChart([]*insightsv1.EventQuery{anyMedian}, nil)),
		"with other statistics and a count": byPlan(trendsChart([]*insightsv1.EventQuery{median, amounts("refund", aggMode), eventRow("purchase", aggTotal)}, nil)),
		"with events of any kind":           byPlan(trendsChart([]*insightsv1.EventQuery{median, anyMedian, eventRow("", aggTotal)}, nil)),
		"of every kind together":            byPlan(trendsChart([]*insightsv1.EventQuery{together(percentile("", 50))}, nil)),
		"of every kind together and apart":  byPlan(trendsChart([]*insightsv1.EventQuery{median, anyMedian, together(eventRow("", aggTotal))}, nil)),
		"an average, and a max, by plan":    byPlan(trendsChart([]*insightsv1.EventQuery{amounts("purchase", aggAvg), amounts("refund", aggMax)}, nil)),
		"a bounce rate by plan":             byPlan(bounces),
		"people, and a count, by plan":      byPlan(trendsChart([]*insightsv1.EventQuery{eventRow("purchase", aggUnique), eventRow("refund", aggTotal)}, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			build := insights.BuildTrendsQuery
			if req.GetSpec().HasSession() {
				build = insights.BuildSessionTrendsQuery
			}
			q, err := build(req, "proj_123")
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(q.SQL(), "FROM events"); n != 1 {
				t.Errorf("events is read %d times:\n%s", n, q.SQL())
			}
			// Only a chart with both kinds of series takes each row twice.
			if twice := strings.Contains(q.SQL(), "ARRAY JOIN"); twice != (name == "of every kind together and apart") {
				t.Errorf("takes each row twice: %v:\n%s", twice, q.SQL())
			}
			// ClickHouse runs a CTE again wherever a statement names it.
			for _, cte := range []string{"matched", "cells", "weighed", "ranked", "folded"} {
				if n := strings.Count(q.SQL(), "FROM "+cte); n > 1 {
					t.Errorf("%s is read %d times:\n%s", cte, n, q.SQL())
				}
			}
		})
	}
}

// Statistics of the same numbers read them from one state, and the values a filter looks for are sent once an event, so
// a chart of several percentiles costs about as much as one.
func TestStatisticsShareTheirNumbers(t *testing.T) {
	filtered := func(ev *insightsv1.EventQuery, plan string) *insightsv1.EventQuery {
		ev.GetEvent().SetFilters(inFilter("plan", []string{plan})[0].GetFilters())
		return ev
	}
	four := func(plan func(i int) string) []*insightsv1.EventQuery {
		return []*insightsv1.EventQuery{
			filtered(percentile("purchase", 50), plan(0)), filtered(percentile("purchase", 90), plan(1)),
			filtered(amounts("purchase", aggTrimmed), plan(2)), filtered(amounts("purchase", aggMode), plan(3)),
		}
	}
	for _, c := range []struct {
		name   string
		events []*insightsv1.EventQuery
		want   int
	}{
		{"of the same events", four(func(int) string { return "pro" }), 1},
		{"of other events each", four(func(i int) string { return fmt.Sprintf("plan-%d", i) }), 4},
	} {
		q := mustBuildTrends(t, trendsChart(c.events, nil))
		if n := strings.Count(q.SQL(), "groupArrayState"); n != c.want {
			t.Errorf("%s: %d states, want %d:\n%s", c.name, n, c.want, q.SQL())
		}
	}
}

// An event without a filter is one of any kind, as it is with an empty one.
func TestTotalsOfAnEventWithoutAFilter(t *testing.T) {
	byPlan := func(t *testing.T, ev *insightsv1.EventQuery) insights.TrendsQuery {
		req := trendsChart([]*insightsv1.EventQuery{ev}, nil)
		req.GetSpec().SetBreakdowns(breakdownsBy("plan"))
		return mustBuildTrends(t, req)
	}
	for name, ev := range map[string]*insightsv1.EventQuery{
		"people":         eventRow("", aggUnique),
		"times a person": eventRow("", aggPerUser),
		"an average":     amounts("", aggAvg),
		"a median":       percentile("", 50),
	} {
		t.Run(name, func(t *testing.T) {
			ev.SetEvent(&commonv1.EventFilter{})
			want := byPlan(t, ev)
			ev.ClearEvent()
			if got := byPlan(t, ev); got.SQL() != want.SQL() || !reflect.DeepEqual(got.Args(), want.Args()) {
				t.Errorf("without a filter:\n%s\n%v\nwith an empty one:\n%s\n%v", got.SQL(), got.Args(), want.SQL(), want.Args())
			}
		})
	}
}

// A type of aggregation that the server doesn't know is an error wherever it stands, never a count of its events.
func TestUnknownAggregationTypeIsAnError(t *testing.T) {
	unknown := amounts("purchase", insightsv1.AggregationType(99))
	for name, events := range map[string][]*insightsv1.EventQuery{
		"alone":              {unknown},
		"before a count":     {unknown, eventRow("purchase", aggTotal)},
		"after a count":      {eventRow("purchase", aggTotal), unknown},
		"before a statistic": {unknown, percentile("purchase", 50)},
		"after a statistic":  {percentile("purchase", 50), unknown},
		"with any event":     {eventRow("", aggTotal), unknown},
	} {
		req := trendsChart(events, nil)
		if q, err := insights.BuildTrendsQuery(req, "proj_123"); err == nil {
			t.Errorf("%s, a chart: no error, but\n%s", name, q.SQL())
		}
		if events[0] != unknown {
			continue // one number goes by the first event
		}
		if q, err := insights.BuildSegmentationQuery(req, "proj_123"); err == nil {
			t.Errorf("%s, one number: no error, but\n%s", name, q.SQL())
		}
	}
}
