package insights

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

var statsFrom = time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)

// statsRequest is a SESSION_STATS request over the day from statsFrom, scoped to
// page_view, for the given metrics (SESSIONS then BOUNCE_RATE when none).
func statsRequest(metrics ...insightsv1.SessionMetric) *insightsv1.QueryRequest {
	if len(metrics) == 0 {
		metrics = []insightsv1.SessionMetric{
			insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
			insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
		}
	}
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
			Session: insightsv1.SessionQuery_builder{
				Metrics: metrics,
				Scope:   commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build(),
		}.Build(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(statsFrom),
			To:   timestamppb.New(statsFrom.Add(24 * time.Hour)),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
	}.Build()
}

// withPrior adds a one-day comparison period that ends gap before statsFrom.
func withPrior(req *insightsv1.QueryRequest, gap time.Duration) *insightsv1.QueryRequest {
	cto := statsFrom.Add(-gap)
	req.SetComparisonTimeRange(commonv1.TimeRange_builder{
		From: timestamppb.New(cto.Add(-24 * time.Hour)),
		To:   timestamppb.New(cto),
	}.Build())
	return req
}

func mustStatsQueries(t *testing.T, req *insightsv1.QueryRequest) []SessionStatsQuery {
	t.Helper()
	qs, err := BuildSessionStatsQueries(req, "p1")
	if err != nil {
		t.Fatalf("BuildSessionStatsQueries: %v", err)
	}
	return qs
}

// hasTimeArg reports whether args binds want; the builder binds a time as
// epoch milliseconds.
func hasTimeArg(args []any, want time.Time) bool {
	return slices.Contains(args, any(want.UnixMilli()))
}

func requireSQL(t *testing.T, sql string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(sql, p) {
			t.Errorf("SQL lacks %q:\n%s", p, sql)
		}
	}
}

// sessionsCTE is the sessions CTE's body in sql.
func sessionsCTE(t *testing.T, sql string) string {
	t.Helper()
	cte, _, found := strings.Cut(sql, "\n)\nSELECT ")
	if !strings.HasPrefix(sql, "WITH sessions AS (") || !found {
		t.Fatalf("no sessions CTE in:\n%s", sql)
	}
	return cte
}

// pointsQuerySQL is what every query that returns the window's points carries.
var pointsQuerySQL = []string{
	"GROUP BY GROUPING SETS ((period), (period, t))",
	"HAVING grouping(t) = 1 OR period = 1",
	"ORDER BY period, grouping(t) DESC, t",
	"SETTINGS use_query_cache = 1",
	"force_grouping_standard_compatibility = 1",
}

func TestBuildSessionStatsQueries_NoComparison(t *testing.T) {
	qs := mustStatsQueries(t, statsRequest())
	if len(qs) != 1 {
		t.Fatalf("got %d queries, want 1", len(qs))
	}
	q := qs[0]
	requireSQL(t, q.SQL(), pointsQuerySQL...)
	requireSQL(t, q.SQL(), "AS period", "AS t", "AS is_total", "max(bot) = 0", "GROUP BY session_id")
	to := statsFrom.Add(24 * time.Hour)
	if !hasTimeArg(q.Args(), statsFrom.Add(-sessionWindowMargin)) || !hasTimeArg(q.Args(), to.Add(sessionWindowMargin)) {
		t.Errorf("read bounds missing from args %v", q.Args())
	}
}

func TestBuildSessionStatsQueries_OneScanReadsBothPeriods(t *testing.T) {
	// Today until 09:00 against the day before, with a gap between them.
	req := withPrior(statsRequest(), 9*time.Hour)
	qs := mustStatsQueries(t, req)
	if len(qs) != 1 {
		t.Fatalf("got %d queries, want 1", len(qs))
	}
	q := qs[0]
	requireSQL(t, q.SQL(), pointsQuerySQL...)
	requireSQL(t, q.SQL(), "multiIf(")
	if !strings.Contains(sessionsCTE(t, q.SQL()), " OR ") {
		t.Errorf("one scan must keep sessions started in either period:\n%s", q.SQL())
	}
	cfrom := statsFrom.Add(-9*time.Hour - 24*time.Hour)
	to := statsFrom.Add(24 * time.Hour)
	if !hasTimeArg(q.Args(), cfrom.Add(-sessionWindowMargin)) || !hasTimeArg(q.Args(), to.Add(sessionWindowMargin)) {
		t.Errorf("one scan must read from the prior's margin to the window's; args %v", q.Args())
	}
	if hasTimeArg(q.Args(), statsFrom.Add(-sessionWindowMargin)) {
		t.Errorf("one scan must not read from the window's own lower margin; args %v", q.Args())
	}
}

func TestBuildSessionStatsQueries_TwoScansPastTheGap(t *testing.T) {
	gap := 30 * 24 * time.Hour
	qs := mustStatsQueries(t, withPrior(statsRequest(), gap))
	if len(qs) != 2 {
		t.Fatalf("got %d queries, want 2", len(qs))
	}
	window, prior := qs[0], qs[1]
	requireSQL(t, window.SQL(), pointsQuerySQL...)
	requireSQL(t, prior.SQL(), "toUInt8(2) AS period", "toUInt8(1) AS is_total", "max(bot) = 0", "SETTINGS use_query_cache = 1")
	// Only the sessions CTE groups: the prior period returns its totals only.
	if got := strings.Count(prior.SQL(), "GROUP BY"); got != 1 {
		t.Errorf("the prior period's query must group sessions only, found %d GROUP BY:\n%s", got, prior.SQL())
	}
	if strings.Contains(sessionsCTE(t, window.SQL()), " OR ") {
		t.Errorf("the window's query must keep only sessions started in the window:\n%s", window.SQL())
	}

	cto := statsFrom.Add(-gap)
	cfrom := cto.Add(-24 * time.Hour)
	if !hasTimeArg(window.Args(), statsFrom.Add(-sessionWindowMargin)) || hasTimeArg(window.Args(), cfrom.Add(-sessionWindowMargin)) {
		t.Errorf("window query must read its own margins only; args %v", window.Args())
	}
	if !hasTimeArg(prior.Args(), cfrom.Add(-sessionWindowMargin)) || !hasTimeArg(prior.Args(), cto.Add(sessionWindowMargin)) {
		t.Errorf("prior query must read its own margins; args %v", prior.Args())
	}
}

// One scan is cheaper exactly while the periods' 24h read margins overlap or
// touch, so the rule is gap <= 48h.
func TestBuildSessionStatsQueries_GapBoundary(t *testing.T) {
	for _, tc := range []struct {
		gap  time.Duration
		want int
	}{
		{0, 1},
		{47 * time.Hour, 1},
		{48 * time.Hour, 1},
		{48*time.Hour + time.Second, 2},
		{49 * time.Hour, 2},
	} {
		t.Run(tc.gap.String(), func(t *testing.T) {
			if got := len(mustStatsQueries(t, withPrior(statsRequest(), tc.gap))); got != tc.want {
				t.Errorf("gap %s: %d queries, want %d", tc.gap, got, tc.want)
			}
		})
	}
}

func TestBuildSessionStatsQueries_ValuesFollowRequestOrder(t *testing.T) {
	metrics := []insightsv1.SessionMetric{
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
		insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION,
	}
	for _, gap := range []time.Duration{0, 30 * 24 * time.Hour} {
		for qi, q := range mustStatsQueries(t, withPrior(statsRequest(metrics...), gap)) {
			for i, m := range metrics {
				expr, err := sessionMetricAggExpr(m)
				if err != nil {
					t.Fatal(err)
				}
				if want := fmt.Sprintf("%s AS value_%d", expr, i); !strings.Contains(q.SQL(), want) {
					t.Errorf("gap %s query %d: want %q:\n%s", gap, qi, want, q.SQL())
				}
			}
			if q.numMetrics != len(metrics) {
				t.Errorf("gap %s query %d: numMetrics = %d, want %d", gap, qi, q.numMetrics, len(metrics))
			}
		}
	}
}

func TestBuildSessionStatsQueries_RefusesWrongShape(t *testing.T) {
	noMetrics := statsRequest()
	noMetrics.GetSpec().GetSession().SetMetrics(nil)
	entry := statsRequest(insightsv1.SessionMetric_SESSION_METRIC_ENTRY)
	noSession := statsRequest()
	noSession.GetSpec().ClearSession()
	for name, req := range map[string]*insightsv1.QueryRequest{"no metrics": noMetrics, "entry": entry, "no session": noSession} {
		if _, err := BuildSessionStatsQueries(req, "p1"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSessionStatsResult(t *testing.T) {
	sessions := insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	bounce := insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE
	metrics := []insightsv1.SessionMetric{bounce, sessions}
	h0, h1 := statsFrom, statsFrom.Add(time.Hour)

	type entry struct {
		metric        insightsv1.SessionMetric
		total         float64
		hasComparison bool
		comparison    float64
		points        [][2]float64 // unix seconds, value
	}
	flatten := func(r *insightsv1.SessionStatsResult) []entry {
		var out []entry
		for _, m := range r.GetMetrics() {
			e := entry{metric: m.GetMetric(), total: m.GetTotal()}
			e.hasComparison, e.comparison = m.HasComparisonTotal(), m.GetComparisonTotal()
			for _, p := range m.GetPoints() {
				e.points = append(e.points, [2]float64{float64(p.GetTime().AsTime().Unix()), p.GetValue()})
			}
			out = append(out, e)
		}
		return out
	}
	t.Run("totals_points_and_comparison_in_request_order", func(t *testing.T) {
		rows := []SessionStatsRow{
			{Period: 1, Total: true, Values: []float64{50, 3}},
			{Period: 1, Time: h0, Values: []float64{50, 2}},
			{Period: 1, Time: h1, Values: []float64{0, 1}},
			{Period: 2, Total: true, Values: []float64{25, 4}},
		}
		got := flatten(sessionStatsResult(metrics, rows, true))
		want := []entry{
			{bounce, 50, true, 25, [][2]float64{{float64(h0.Unix()), 50}, {float64(h1.Unix()), 0}}},
			{sessions, 3, true, 4, [][2]float64{{float64(h0.Unix()), 2}, {float64(h1.Unix()), 1}}},
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
	})

	t.Run("no_rows_reads_zero_with_comparison_present", func(t *testing.T) {
		got := flatten(sessionStatsResult(metrics, nil, true))
		want := []entry{{bounce, 0, true, 0, nil}, {sessions, 0, true, 0, nil}}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
	})

	t.Run("no_comparison_leaves_comparison_total_absent", func(t *testing.T) {
		rows := []SessionStatsRow{{Period: 1, Total: true, Values: []float64{10, 1}}}
		for _, e := range flatten(sessionStatsResult(metrics, rows, false)) {
			if e.hasComparison {
				t.Errorf("%v: comparison_total = %v, want absent", e.metric, e.comparison)
			}
		}
	})

	t.Run("comparison_points_are_never_returned", func(t *testing.T) {
		rows := []SessionStatsRow{{Period: 2, Time: h0, Values: []float64{1, 1}}}
		for _, e := range flatten(sessionStatsResult(metrics, rows, true)) {
			if len(e.points) != 0 {
				t.Errorf("%v: points %v, want none from the comparison period", e.metric, e.points)
			}
		}
	})
}
