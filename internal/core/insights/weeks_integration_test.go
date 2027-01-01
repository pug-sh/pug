package insights_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// The charts by week stand side by side on a dashboard, so all of them have to cut time at the same moments, whichever
// table or query answers. One person comes in the last minute of a Sunday, and two as the Monday after it begins.
func TestIntegration_EveryChartCutsTheSameWeeks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	executor, on30m := insights.NewExecutor(ch.Conn), insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))

	type point struct {
		at    time.Time
		value float64
	}
	trends := func(resp *insightsv1.QueryResponse) (points []point) {
		for _, series := range resp.GetTrends().GetSeries() {
			for _, p := range series.GetPoints() {
				points = append(points, point{p.GetTime().AsTime(), p.GetValue()})
			}
		}
		return points
	}
	// ofCohorts has a point for each cohort: value of it, which is how many joined or what was spent on them.
	ofCohorts := func(value func(*insightsv1.RetentionCohort) float64) func(*insightsv1.QueryResponse) []point {
		return func(resp *insightsv1.QueryResponse) (points []point) {
			for _, series := range resp.GetRetention().GetSeries() {
				for _, cohort := range series.GetCohorts() {
					start, err := time.Parse(time.RFC3339, cohort.GetCohort())
					if err != nil {
						t.Fatal(err)
					}
					points = append(points, point{start, value(cohort)})
				}
			}
			return points
		}
	}
	joined := ofCohorts((*insightsv1.RetentionCohort).GetCohortSize)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	views := func(agg insightsv1.AggregationType, filters ...*commonv1.PropertyFilter) *insightsv1.QueryRequest {
		spec := parityTrendsSpec(agg, "", false, false)
		spec.GetEvents()[0].GetEvent().SetFilters(filters)
		return insightsv1.QueryRequest_builder{Spec: spec}.Build()
	}
	retention := func(change func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
		req := lifetimeValueRequest()
		change(req.GetSpec())
		return req
	}

	for _, zone := range []string{"UTC", "Asia/Kolkata"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		local := func(day, hour, minute int) time.Time { return time.Date(2026, 3, day, hour, minute, 0, 0, loc) }
		var events []action
		for _, visit := range []struct {
			user string
			at   time.Time
		}{{"ann", local(8, 23, 59)}, {"bob", local(9, 0, 0)}, {"cat", local(9, 0, 0)}} {
			for i, kind := range []string{"page_view", "signup", "purchase", "ad_spend"} {
				events = append(events, action{
					kind: kind, user: visit.user, at: visit.at.Add(time.Duration(i) * time.Second),
					amount: 1.0, props: []string{"name", visit.user}, session: zone + visit.user,
				})
			}
		}
		insertActions(t, ch.Conn, zone, events...)

		for _, c := range []struct {
			name   string
			req    *insightsv1.QueryRequest
			from   *insights.Executor
			serves func(*insightsv1.QueryRequest, time.Time) bool // whether the rollup in question answers, nil for none
			points func(*insightsv1.QueryResponse) []point
		}{
			{"pageviews from the daily rollup", views(total), executor, insights.DailyRollupServes, trends},
			{"pageviews from the 30-minute rollup", views(total), on30m, insights.Rollup30mServes, trends},
			{"pageviews with a filter", views(total, filterBy("name", isSet)), executor, nil, trends},
			{"different names", func() *insightsv1.QueryRequest {
				req := views(insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT)
				req.GetSpec().GetEvents()[0].SetAggregationProperty("name")
				return req
			}(), executor, nil, trends},
			{"sessions", sessionTrendsReq(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, "", local(2, 0, 0), local(16, 0, 0)), executor, nil, trends},
			{"session stats", sessionStatsQuery([]insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS}, local(2, 0, 0), local(16, 0, 0), time.Time{}, time.Time{}, insightsv1.Granularity_GRANULARITY_WEEK), executor, nil, func(resp *insightsv1.QueryResponse) (points []point) {
				for _, p := range resp.GetSessionStats().GetMetrics()[0].GetPoints() {
					points = append(points, point{p.GetTime().AsTime(), p.GetValue()})
				}
				return points
			}},
			{"who came back", retention(func(spec *insightsv1.InsightQuerySpec) {
				spec.ClearRetentionMeasure()
				spec.GetEvents()[1].ClearAggregation()
				spec.GetEvents()[1].ClearAggregationProperty()
			}), executor, nil, joined},
			{"lifetime value", lifetimeValueRequest(), executor, nil, joined},
			{"lifetime value on some days", retention(func(spec *insightsv1.InsightQuerySpec) {
				spec.SetRetentionDayRanges([]*insightsv1.RetentionDayRange{insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(0), LastDay: proto.Int32(1)}.Build()})
			}), executor, nil, joined},
			{"ad spend", retention(func(spec *insightsv1.InsightQuerySpec) {
				spec.SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND)
				spec.SetRetentionSpend(insightsv1.RetentionSpend_builder{
					Event: commonv1.EventFilter_builder{Kind: proto.String("ad_spend")}.Build(), AmountProperty: proto.String("amount"),
				}.Build())
			}), executor, nil, ofCohorts((*insightsv1.RetentionCohort).GetSpend)},
			{"new people", newAndLostReq("signup"), executor, nil, func(resp *insightsv1.QueryResponse) (points []point) {
				for _, p := range resp.GetNewAndLost().GetPeriods() {
					points = append(points, point{p.GetTime().AsTime(), float64(p.GetNewCount())})
				}
				return points
			}},
			{"a funnel over time", overTime(funnelReq(time.Hour, funnelStep("signup"), funnelStep("purchase"))), executor, nil, func(resp *insightsv1.QueryResponse) (points []point) {
				for _, p := range resp.GetFunnel().GetSeries()[0].GetPoints() {
					points = append(points, point{p.GetTime().AsTime(), float64(p.GetStartedCount())})
				}
				return points
			}},
		} {
			t.Run(zone+"/"+c.name, func(t *testing.T) {
				now := local(20, 0, 0)
				c.req.SetTimeRange(statsRange(local(2, 0, 0), local(16, 0, 0)))
				c.req.SetGranularity(insightsv1.Granularity_GRANULARITY_WEEK)
				c.req.SetTimezone(zone)
				if err := protovalidate.Validate(c.req); err != nil {
					t.Fatal(err)
				}
				if c.serves != nil && !c.serves(c.req, now) {
					if zone != "UTC" {
						t.Skip("the daily rollup's days are UTC's")
					}
					t.Fatal("no rollup answers")
				}
				resp, err := insights.ExecuteQuery(t.Context(), c.from, zone, c.req, now)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, p := range c.points(resp) {
					got = append(got, fmt.Sprintf("%v from %s", p.value, p.at.In(loc).Format("Mon 2 Jan 15:04")))
				}
				if got, want := strings.Join(got, ", "), "1 from Mon 2 Mar 00:00, 2 from Mon 9 Mar 00:00"; got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}
