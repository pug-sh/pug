package insights_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// statsDay is the window's first day in most cases below.
var statsDay = time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)

const statsDayLen = 24 * time.Hour

var (
	mSessions = insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	mEvents   = insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION
	mBounce   = insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE
	mDuration = insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION
	// The stat strip's order.
	stripMetrics = []insightsv1.SessionMetric{mSessions, mEvents, mBounce, mDuration}
)

// statsSession is one seeded session: a page_view at start, a page_view at each
// of more and a click at each of clicks, as offsets from start.
type statsSession struct {
	id     int
	start  time.Time
	more   []time.Duration
	clicks []time.Duration
	user   string
	props  map[string]chcol.Variant
}

func seedStatsSessions(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID string, sessions ...statsSession) {
	t.Helper()
	for _, s := range sessions {
		sessionID := fmt.Sprintf("00000000-0000-0000-0000-%012d", s.id)
		user := s.user
		if user == "" {
			user = fmt.Sprintf("u%d", s.id)
		}
		insert := func(kind string, at time.Time) {
			if err := insertEventInSession(ctx, ch.Conn, projectID, uuid.NewString(), kind, user, sessionID, at, s.props); err != nil {
				t.Fatalf("seed session %d: %v", s.id, err)
			}
		}
		insert("page_view", s.start)
		for _, d := range s.more {
			insert("page_view", s.start.Add(d))
		}
		for _, d := range s.clicks {
			insert("click", s.start.Add(d))
		}
	}
}

func statsTimeRange(from, to time.Time) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
}

// sessionStatsQuery asks for metrics over [from, to), scoped to page_view, with
// [cfrom, cto) as the comparison unless cfrom is zero.
func sessionStatsQuery(metrics []insightsv1.SessionMetric, from, to, cfrom, cto time.Time, g insightsv1.Granularity) *insightsv1.QueryRequest {
	req := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
			Session: insightsv1.SessionQuery_builder{
				Metrics: metrics,
				Scope:   commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build(),
		}.Build(),
		TimeRange:   statsTimeRange(from, to),
		Granularity: g.Enum(),
	}.Build()
	if !cfrom.IsZero() {
		req.SetComparisonTimeRange(statsTimeRange(cfrom, cto))
	}
	return req
}

// singleMetric is req as one metric's SEGMENTATION or TRENDS over tr: the
// queries a client ran per metric before session stats existed.
func singleMetric(req *insightsv1.QueryRequest, m insightsv1.SessionMetric, typ insightsv1.InsightType, tr *commonv1.TimeRange) *insightsv1.QueryRequest {
	out := proto.CloneOf(req)
	out.ClearComparisonTimeRange()
	out.SetTimeRange(proto.CloneOf(tr))
	out.GetSpec().SetInsightType(typ)
	out.GetSpec().GetSession().SetMetrics(nil)
	out.GetSpec().GetSession().SetMetric(m)
	return out
}

func near(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b))
}

type statsPoint struct {
	at    int64
	value float64
}

func statsPoints(points []*insightsv1.DataPoint) []statsPoint {
	out := make([]statsPoint, 0, len(points))
	for _, p := range points {
		out = append(out, statsPoint{p.GetTime().AsTime().Unix(), p.GetValue()})
	}
	return out
}

func samePoints(a, b []statsPoint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].at != b[i].at || !near(a[i].value, b[i].value) {
			return false
		}
	}
	return true
}

// statsTotals is one period's totals per metric, keyed by metric.
type statsTotals map[insightsv1.SessionMetric]float64

// runSessionStats runs req and requires every entry to equal the single-metric
// queries for its metric: SEGMENTATION over time_range and over
// comparison_time_range, and TRENDS over time_range. It returns the window's and
// the comparison's totals.
func runSessionStats(t *testing.T, ctx context.Context, executor *insights.Executor, projectID string, req *insightsv1.QueryRequest) (window, prior statsTotals) {
	t.Helper()
	resp, err := insights.ExecuteQuery(ctx, executor, projectID, req, time.Now())
	if err != nil {
		t.Fatalf("session stats: %v", err)
	}
	entries := resp.GetSessionStats().GetMetrics()
	metrics := req.GetSpec().GetSession().GetMetrics()
	if len(entries) != len(metrics) {
		t.Fatalf("got %d entries, want %d", len(entries), len(metrics))
	}
	run := func(r *insightsv1.QueryRequest) *insightsv1.QueryResponse {
		t.Helper()
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, r, time.Now())
		if err != nil {
			t.Fatalf("single-metric %v: %v", r.GetSpec().GetInsightType(), err)
		}
		return resp
	}

	window, prior = statsTotals{}, statsTotals{}
	for i, m := range metrics {
		got := entries[i]
		if got.GetMetric() != m {
			t.Errorf("entry %d is %v, want %v", i, got.GetMetric(), m)
		}
		window[m] = got.GetTotal()

		seg := run(singleMetric(req, m, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, req.GetTimeRange()))
		if want := seg.GetSegmentation().GetTotal(); !near(got.GetTotal(), want) {
			t.Errorf("%v total = %v, want %v as SEGMENTATION", m, got.GetTotal(), want)
		}

		switch {
		case req.HasComparisonTimeRange():
			prior[m] = got.GetComparisonTotal()
			seg := run(singleMetric(req, m, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, req.GetComparisonTimeRange()))
			if want := seg.GetSegmentation().GetTotal(); !got.HasComparisonTotal() || !near(got.GetComparisonTotal(), want) {
				t.Errorf("%v comparison_total = %v (present %v), want %v as SEGMENTATION", m, got.GetComparisonTotal(), got.HasComparisonTotal(), want)
			}
		case got.HasComparisonTotal():
			t.Errorf("%v comparison_total = %v with no comparison_time_range", m, got.GetComparisonTotal())
		}

		trends := run(singleMetric(req, m, insightsv1.InsightType_INSIGHT_TYPE_TRENDS, req.GetTimeRange()))
		var want []statsPoint
		switch series := trends.GetTrends().GetSeries(); len(series) {
		case 0:
		case 1:
			want = statsPoints(series[0].GetPoints())
		default:
			t.Fatalf("%v TRENDS returned %d series, want at most 1", m, len(series))
		}
		if gotPts := statsPoints(got.GetPoints()); !samePoints(gotPts, want) {
			t.Errorf("%v points = %v, want %v as TRENDS", m, gotPts, want)
		}
	}
	return window, prior
}

// requireTotals checks hand-computed totals, so a parity check can't pass on
// data that never reached the period it was meant for.
func requireTotals(t *testing.T, label string, got, want statsTotals) {
	t.Helper()
	for m, w := range want {
		if g, ok := got[m]; !ok || !near(g, w) {
			t.Errorf("%s %v = %v, want %v", label, m, g, w)
		}
	}
}

func requireQueryCount(t *testing.T, req *insightsv1.QueryRequest, want int) {
	t.Helper()
	qs, err := insights.BuildSessionStatsQueries(req, "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != want {
		t.Fatalf("%d queries, want %d", len(qs), want)
	}
}

func TestIntegrationSessionStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	d := statsDay
	day := insightsv1.Granularity_GRANULARITY_DAY
	hour := insightsv1.Granularity_GRANULARITY_HOUR

	// A rolling week against the week before (gap 0, one scan), with sessions
	// straddling every edge.
	const rolling = "proj_stats_rolling"
	seedStatsSessions(t, ctx, ch, rolling,
		statsSession{id: 1, start: d.Add(-6*statsDayLen + 10*time.Hour), more: []time.Duration{5 * time.Minute, 10 * time.Minute}},
		statsSession{id: 2, start: d.Add(-3*statsDayLen + 8*time.Hour)},
		// Starts in the prior week and ends in this one: the prior's, all 20 minutes.
		statsSession{id: 3, start: d.Add(-10 * time.Minute), more: []time.Duration{20 * time.Minute}},
		// Starts exactly where the prior week ends: this week's only.
		statsSession{id: 4, start: d, more: []time.Duration{time.Minute}},
		statsSession{id: 5, start: d.Add(2*statsDayLen + 12*time.Hour)},
		// Starts in this week and ends past it: this week's, all 40 minutes.
		statsSession{id: 6, start: d.Add(7*statsDayLen - 30*time.Minute), more: []time.Duration{20 * time.Minute, 40 * time.Minute}},
		// Starts before the prior week: neither week's, though it ends inside one.
		statsSession{id: 7, start: d.Add(-7*statsDayLen - 10*time.Minute), more: []time.Duration{20 * time.Minute}},
	)
	rollingReq := func(metrics ...insightsv1.SessionMetric) *insightsv1.QueryRequest {
		return sessionStatsQuery(metrics, d, d.Add(7*statsDayLen), d.Add(-7*statsDayLen), d, day)
	}

	t.Run("rolling_week_one_scan_with_straddlers", func(t *testing.T) {
		req := rollingReq(stripMetrics...)
		requireQueryCount(t, req, 1)
		window, prior := runSessionStats(t, ctx, executor, rolling, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 3, mEvents: 2, mBounce: 100.0 / 3, mDuration: (60 + 0 + 2400) / 3.0})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 3, mEvents: 2, mBounce: 100.0 / 3, mDuration: (600 + 0 + 1200) / 3.0})
	})

	t.Run("order_follows_the_request", func(t *testing.T) {
		runSessionStats(t, ctx, executor, rolling, rollingReq(mDuration, mBounce, mSessions, mEvents))
	})

	t.Run("one_metric", func(t *testing.T) {
		window, _ := runSessionStats(t, ctx, executor, rolling, rollingReq(mBounce))
		requireTotals(t, "window", window, statsTotals{mBounce: 100.0 / 3})
	})

	t.Run("points_bucket_in_the_reporting_zone", func(t *testing.T) {
		for _, g := range []insightsv1.Granularity{hour, day} {
			req := rollingReq(stripMetrics...)
			req.SetGranularity(g)
			req.SetTimezone("America/New_York")
			runSessionStats(t, ctx, executor, rolling, req)
		}
	})

	t.Run("no_comparison", func(t *testing.T) {
		req := sessionStatsQuery(stripMetrics, d, d.Add(7*statsDayLen), time.Time{}, time.Time{}, day)
		window, _ := runSessionStats(t, ctx, executor, rolling, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 3})
	})

	// Today until 09:17 against yesterday until 09:17 (one scan across a gap).
	// The twin project lacks the sessions in the gap and must answer the same.
	const today, todayNoGap = "proj_stats_today", "proj_stats_today_nogap"
	todaySessions := []statsSession{
		{id: 11, start: d.Add(-statsDayLen + 8*time.Hour), more: []time.Duration{3 * time.Minute}},
		{id: 12, start: d.Add(-statsDayLen + 9*time.Hour + 10*time.Minute)},
		{id: 15, start: d.Add(7 * time.Hour), more: []time.Duration{2 * time.Minute}},
		{id: 16, start: d.Add(9 * time.Hour)},
	}
	seedStatsSessions(t, ctx, ch, todayNoGap, todaySessions...)
	seedStatsSessions(t, ctx, ch, today, append(todaySessions,
		statsSession{id: 13, start: d.Add(-statsDayLen + 12*time.Hour), more: []time.Duration{5 * time.Minute, 6 * time.Minute}},
		statsSession{id: 14, start: d.Add(-statsDayLen + 20*time.Hour)},
	)...)

	t.Run("today_against_yesterday_so_far_ignores_the_gap", func(t *testing.T) {
		soFar := 9*time.Hour + 17*time.Minute
		req := sessionStatsQuery(stripMetrics, d, d.Add(soFar), d.Add(-statsDayLen), d.Add(-statsDayLen+soFar), hour)
		requireQueryCount(t, req, 1)
		window, prior := runSessionStats(t, ctx, executor, today, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 2, mEvents: 1.5, mBounce: 50, mDuration: 60})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 2, mEvents: 1.5, mBounce: 50, mDuration: 90})
		window2, prior2 := runSessionStats(t, ctx, executor, todayNoGap, req)
		requireTotals(t, "window without the gap's sessions", window2, window)
		requireTotals(t, "prior without the gap's sessions", prior2, prior)
	})

	// This month so far against last month to the same day (two scans).
	const month = "proj_stats_month"
	mar1 := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	seedStatsSessions(t, ctx, ch, month,
		statsSession{id: 21, start: feb1.Add(2*statsDayLen + 10*time.Hour), more: []time.Duration{10 * time.Minute}},
		statsSession{id: 22, start: feb1.Add(13*statsDayLen + 23*time.Hour)},
		statsSession{id: 23, start: feb1.Add(19*statsDayLen + 12*time.Hour), more: []time.Duration{time.Minute}},
		statsSession{id: 24, start: mar1.Add(statsDayLen + 9*time.Hour), more: []time.Duration{5 * time.Minute, 7 * time.Minute}},
		statsSession{id: 25, start: mar1.Add(14*statsDayLen + 8*time.Hour + 59*time.Minute), more: []time.Duration{30 * time.Minute}},
	)

	t.Run("month_so_far_two_scans", func(t *testing.T) {
		soFar := 14*statsDayLen + 9*time.Hour
		req := sessionStatsQuery(stripMetrics, mar1, mar1.Add(soFar), feb1, feb1.Add(soFar), day)
		requireQueryCount(t, req, 2)
		window, prior := runSessionStats(t, ctx, executor, month, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 2, mEvents: 2.5, mBounce: 0, mDuration: (420 + 1800) / 2.0})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 2, mEvents: 1.5, mBounce: 50, mDuration: 300})
	})

	// Sessions of 24 hours or more. L1 starts in the prior day and runs 60 hours;
	// L2's first event falls before the window's own read, 26 hours before its
	// second.
	const long = "proj_stats_long"
	every12h := []time.Duration{12 * time.Hour, 24 * time.Hour, 36 * time.Hour, 48 * time.Hour, 60 * time.Hour}
	seedStatsSessions(t, ctx, ch, long,
		statsSession{id: 31, start: d.Add(-statsDayLen + time.Hour), more: every12h},
		statsSession{id: 32, start: d.Add(-26 * time.Hour), more: []time.Duration{28 * time.Hour, 28*time.Hour + 30*time.Minute}},
		statsSession{id: 33, start: d.Add(-statsDayLen + 5*time.Hour), more: []time.Duration{10 * time.Minute}},
		statsSession{id: 34, start: d.Add(5 * time.Hour)},
		// For the two-scan form: the same shapes around a prior period 9 days back.
		statsSession{id: 35, start: d.Add(-10*statsDayLen + time.Hour), more: every12h},
	)

	t.Run("long_sessions_one_scan_reads_the_union", func(t *testing.T) {
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), d.Add(-statsDayLen), d, day)
		requireQueryCount(t, req, 1)
		resp, err := insights.ExecuteQuery(ctx, executor, long, req, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		// Pinned as it is. The separate queries read each period's own margins:
		// the window's sees L2 start at d+02:00, the prior's cuts L1 at d+24h. One
		// scan reads both periods' margins, so L2 starts before either period and
		// L1 keeps all six events. A change to this answer must be deliberate.
		window, prior := statsTotals{}, statsTotals{}
		for _, e := range resp.GetSessionStats().GetMetrics() {
			window[e.GetMetric()], prior[e.GetMetric()] = e.GetTotal(), e.GetComparisonTotal()
		}
		requireTotals(t, "window", window, statsTotals{mSessions: 1, mEvents: 1, mBounce: 100, mDuration: 0})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 2, mEvents: 4, mBounce: 0, mDuration: (216000 + 600) / 2.0})
	})

	t.Run("long_sessions_two_scans_match_the_separate_queries", func(t *testing.T) {
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), d.Add(-10*statsDayLen), d.Add(-9*statsDayLen), day)
		requireQueryCount(t, req, 2)
		window, prior := runSessionStats(t, ctx, executor, long, req)
		// The window's own read starts L2 at d+02:00; the prior's own read cuts
		// its L1 twin at four events.
		requireTotals(t, "window", window, statsTotals{mSessions: 2, mEvents: 1.5, mBounce: 50, mDuration: 900})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 1, mEvents: 4, mDuration: 129600})
	})

	t.Run("empty_periods", func(t *testing.T) {
		const empty, priorOnly, windowOnly = "proj_stats_empty", "proj_stats_prior_only", "proj_stats_window_only"
		seedStatsSessions(t, ctx, ch, priorOnly, statsSession{id: 41, start: d.Add(-12 * time.Hour)})
		seedStatsSessions(t, ctx, ch, windowOnly, statsSession{id: 42, start: d.Add(12 * time.Hour)})
		for _, cfrom := range []time.Time{d.Add(-statsDayLen), d.Add(-30 * statsDayLen)} {
			req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), cfrom, cfrom.Add(statsDayLen), day)
			for project, want := range map[string][2]float64{empty: {0, 0}, priorOnly: {0, 1}, windowOnly: {1, 0}} {
				if project == priorOnly && cfrom != d.Add(-statsDayLen) {
					want[1] = 0
				}
				window, prior := runSessionStats(t, ctx, executor, project, req)
				requireTotals(t, project+" window", window, statsTotals{mSessions: want[0]})
				requireTotals(t, project+" prior", prior, statsTotals{mSessions: want[1]})
			}
		}
	})

	t.Run("bots", func(t *testing.T) {
		const bots = "proj_stats_bots"
		bot := map[string]chcol.Variant{"$bot": chcol.NewVariantWithType(true, "Bool")}
		seedStatsSessions(t, ctx, ch, bots,
			statsSession{id: 51, start: d.Add(-12 * time.Hour)},
			statsSession{id: 52, start: d.Add(12 * time.Hour), more: []time.Duration{time.Minute}},
			statsSession{id: 53, start: d.Add(-11 * time.Hour), props: bot},
			statsSession{id: 54, start: d.Add(11 * time.Hour), props: bot},
		)
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), d.Add(-statsDayLen), d, day)
		window, prior := runSessionStats(t, ctx, executor, bots, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 1})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 1})
		req.GetSpec().SetIncludeBots(true)
		window, prior = runSessionStats(t, ctx, executor, bots, req)
		requireTotals(t, "window with bots", window, statsTotals{mSessions: 2})
		requireTotals(t, "prior with bots", prior, statsTotals{mSessions: 2})
	})

	t.Run("cookieless_sessions_count", func(t *testing.T) {
		const cl = "proj_stats_cookieless"
		seedStatsSessions(t, ctx, ch, cl,
			statsSession{id: 61, start: d.Add(-12 * time.Hour), user: cookieless.IDPrefix + "a"},
			statsSession{id: 62, start: d.Add(12 * time.Hour), user: cookieless.IDPrefix + "b"},
			statsSession{id: 63, start: d.Add(13 * time.Hour)},
		)
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), d.Add(-statsDayLen), d, day)
		window, prior := runSessionStats(t, ctx, executor, cl, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 2})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 1})
	})

	t.Run("scope_and_filters", func(t *testing.T) {
		const scoped = "proj_stats_scoped"
		country := func(c string) map[string]chcol.Variant {
			return map[string]chcol.Variant{"$country": chcol.NewVariantWithType(c, "String")}
		}
		seedStatsSessions(t, ctx, ch, scoped,
			statsSession{id: 71, start: d.Add(-14 * time.Hour), more: []time.Duration{2 * time.Minute}, clicks: []time.Duration{time.Minute}, props: country("US")},
			statsSession{id: 72, start: d.Add(-13 * time.Hour), props: country("DE")},
			statsSession{id: 73, start: d.Add(10 * time.Hour), clicks: []time.Duration{-2 * time.Minute}, props: country("US")},
			statsSession{id: 74, start: d.Add(11 * time.Hour), more: []time.Duration{5 * time.Minute}, props: country("US")},
		)
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen), d.Add(-statsDayLen), d, hour)
		req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("$country"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("US"),
			}.Build()},
		}.Build()})
		req.GetSpec().SetFilterGroupsOperator(commonv1.LogicalOperator_LOGICAL_OPERATOR_AND)
		window, prior := runSessionStats(t, ctx, executor, scoped, req)
		// Clicks fall outside the page_view scope, and DE outside the filter.
		requireTotals(t, "window", window, statsTotals{mSessions: 2, mEvents: 1.5, mBounce: 50, mDuration: 150})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 1, mEvents: 2, mBounce: 0, mDuration: 120})
	})

	t.Run("inclusive_end_under_the_30m_executor", func(t *testing.T) {
		// Yesterday against the day before, as a closed preset sends them: each
		// ends a millisecond before midnight. The 30-minute executor moves both
		// ends onto midnight, so the session starting in the last millisecond of
		// the prior day counts there, as it does in the single-metric query.
		const inclusive = "proj_stats_inclusive"
		seedStatsSessions(t, ctx, ch, inclusive,
			statsSession{id: 81, start: d.Add(-time.Millisecond)},
			statsSession{id: 82, start: d.Add(6 * time.Hour)},
		)
		executor30 := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
		req := sessionStatsQuery(stripMetrics, d, d.Add(statsDayLen-time.Millisecond), d.Add(-statsDayLen), d.Add(-time.Millisecond), day)
		window, prior := runSessionStats(t, ctx, executor30, inclusive, req)
		requireTotals(t, "window", window, statsTotals{mSessions: 1})
		requireTotals(t, "prior", prior, statsTotals{mSessions: 1})
	})
}
