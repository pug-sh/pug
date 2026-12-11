package insights

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// sessionStatsOneScanMaxGap is the widest gap between the comparison period's
// end and the window's start that still reads both periods in one scan. Each
// period reads sessionWindowMargin either side, so up to this gap the two reads
// overlap or touch, and one read costs less than two.
const sessionStatsOneScanMaxGap = 2 * sessionWindowMargin

// SessionStatsQuery is one ClickHouse query of a SESSION_STATS request. Its rows
// are (period, t, is_total, value_0 .. value_N-1), a value per requested metric
// in request order. period 1 is time_range and 2 comparison_time_range; is_total
// marks a period's totals row, and every other row is a point of the window at
// bucket t.
type SessionStatsQuery struct {
	sql        string
	args       []any
	numMetrics int
}

func (q SessionStatsQuery) SQL() string     { return q.sql }
func (q SessionStatsQuery) Args() []any     { return q.args }
func (q SessionStatsQuery) NumMetrics() int { return q.numMetrics }

// BuildSessionStatsQueries returns the queries a SESSION_STATS request runs.
//
// With no comparison, or one ending at most sessionStatsOneScanMaxGap before the
// window starts, it is one query: the sessions of both periods are grouped once,
// each labelled with the period it started in, and GROUPING SETS returns each
// period's totals and the window's points. A session that started in neither
// period, in the gap between them, is dropped before labelling.
//
// Past that gap, the window and the comparison each get a query reading their
// own margins, so the read never spans the gap. The two-query form matches the
// single-metric queries exactly; the one-query form reads the union's margins,
// so a session lasting 24 hours or more can gain events either period's own
// read would have cut off. See docs/architecture/insights.md (Session stats).
func BuildSessionStatsQueries(req *insightsv1.QueryRequest, projectID string) ([]SessionStatsQuery, error) {
	spec := req.GetSpec()
	metrics := spec.GetSession().GetMetrics()
	if len(metrics) == 0 {
		return nil, errors.New("session.metrics is required")
	}
	values := make([]string, len(metrics))
	for i, m := range metrics {
		if !sessionStatsMetric(m) {
			return nil, fmt.Errorf("unsupported metric %s", m)
		}
		expr, err := sessionMetricAggExpr(m)
		if err != nil {
			return nil, err
		}
		values[i] = fmt.Sprintf("%s AS value_%d", expr, i)
	}
	bucket, err := bucketExpr(req.GetGranularity(), "start_time", req.GetTimezone())
	if err != nil {
		return nil, err
	}

	from := req.GetTimeRange().GetFrom().AsTime()
	to := req.GetTimeRange().GetTo().AsTime()
	window := sessionStartedIn(from, to)
	if !req.HasComparisonTimeRange() {
		q, err := sessionStatsWithPoints(spec, projectID, from, to, window, window, bucket, values)
		if err != nil {
			return nil, err
		}
		return []SessionStatsQuery{q}, nil
	}

	cfrom := req.GetComparisonTimeRange().GetFrom().AsTime()
	cto := req.GetComparisonTimeRange().GetTo().AsTime()
	prior := sessionStartedIn(cfrom, cto)
	if from.Sub(cto) <= sessionStatsOneScanMaxGap {
		q, err := sessionStatsWithPoints(spec, projectID, cfrom, to, chq.Or(window, prior), window, bucket, values)
		if err != nil {
			return nil, err
		}
		return []SessionStatsQuery{q}, nil
	}

	current, err := sessionStatsWithPoints(spec, projectID, from, to, window, window, bucket, values)
	if err != nil {
		return nil, err
	}
	totals, err := sessionStatsPriorTotals(spec, projectID, cfrom, cto, prior, values)
	if err != nil {
		return nil, err
	}
	return []SessionStatsQuery{current, totals}, nil
}

// sessionStatsWithPoints reads the events of [readFrom, readTo) and its margins,
// keeps the sessions whose start satisfies keep, and labels each 1 when it started in window and 2 otherwise.
// It returns every period's totals and the window's points. A totals row's t is
// the type's default, which a real bucket could equal, so grouping(t), not t,
// tells the two apart.
func sessionStatsWithPoints(
	spec *insightsv1.InsightQuerySpec,
	projectID string,
	readFrom, readTo time.Time,
	keep, window chq.Condition,
	bucket string,
	values []string,
) (SessionStatsQuery, error) {
	sessions, err := sessionRowsQuery(spec, projectID, readFrom, readTo, keep)
	if err != nil {
		return SessionStatsQuery{}, err
	}
	q := chq.NewQuery().
		With("sessions", sessions).
		SelectExpr("multiIf("+window.SQL()+", 1, 2) AS period", window.Args()...).
		Select(bucket+" AS t", "toUInt8(grouping(t)) AS is_total").
		Select(values...).
		From("sessions").
		GroupBy("GROUPING SETS ((period), (period, t))").
		Having("grouping(t) = 1 OR period = 1").
		OrderBy("period", "grouping(t) DESC", "t").
		WithQueryCache(analyticsCacheTTL).
		WithStandardGrouping()
	return buildSessionStatsQuery(q, len(values))
}

// sessionStatsPriorTotals returns the comparison period's totals as one row.
// With no GROUP BY, an empty period still yields that row, with the zeros the
// metric expressions give no sessions.
func sessionStatsPriorTotals(
	spec *insightsv1.InsightQuerySpec,
	projectID string,
	from, to time.Time,
	started chq.Condition,
	values []string,
) (SessionStatsQuery, error) {
	sessions, err := sessionRowsQuery(spec, projectID, from, to, started)
	if err != nil {
		return SessionStatsQuery{}, err
	}
	q := chq.NewQuery().
		With("sessions", sessions).
		Select("toUInt8(2) AS period", "toDateTime(0) AS t", "toUInt8(1) AS is_total").
		Select(values...).
		From("sessions").
		WithQueryCache(analyticsCacheTTL)
	return buildSessionStatsQuery(q, len(values))
}

func buildSessionStatsQuery(q *chq.Query, numMetrics int) (SessionStatsQuery, error) {
	sql, args, err := q.Build()
	if err != nil {
		return SessionStatsQuery{}, err
	}
	return SessionStatsQuery{sql: sql, args: args, numMetrics: numMetrics}, nil
}

// SessionStatsRow is one row of a SessionStatsQuery: a period's totals, or a
// point of the window at bucket Time. Values holds one value per metric, in
// request order.
type SessionStatsRow struct {
	Period uint8
	Time   time.Time
	Total  bool
	Values []float64
}

// sessionStatsResult assembles the rows of every query of a request into one
// entry per metric, in request order. A period with no sessions has no rows, so
// its totals read 0, as a single-metric query answers for no sessions.
// comparison_total is set only when the request has a comparison, and only the
// window has points.
func sessionStatsResult(metrics []insightsv1.SessionMetric, rows []SessionStatsRow, withComparison bool) *insightsv1.SessionStatsResult {
	entries := make([]*insightsv1.SessionMetricStats, len(metrics))
	for i, m := range metrics {
		entries[i] = insightsv1.SessionMetricStats_builder{Metric: m.Enum(), Total: proto.Float64(0)}.Build()
		if withComparison {
			entries[i].SetComparisonTotal(0)
		}
	}
	for _, row := range rows {
		for i, e := range entries {
			v := row.Values[i]
			switch {
			case row.Period == 1 && row.Total:
				e.SetTotal(v)
			case row.Period == 1:
				point := insightsv1.DataPoint_builder{Time: timestamppb.New(row.Time), Value: proto.Float64(v)}.Build()
				e.SetPoints(append(e.GetPoints(), point))
			case row.Total && withComparison:
				e.SetComparisonTotal(v)
			}
		}
	}
	return insightsv1.SessionStatsResult_builder{Metrics: entries}.Build()
}

// sessionStatsMetric reports whether m may be listed in session.metrics. ENTRY
// and EXIT count sessions per page, so they need a breakdown, which session
// stats doesn't take.
func sessionStatsMetric(m insightsv1.SessionMetric) bool {
	switch m {
	case insightsv1.SessionMetric_SESSION_METRIC_SESSIONS,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION,
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION:
		return true
	case insightsv1.SessionMetric_SESSION_METRIC_UNSPECIFIED,
		insightsv1.SessionMetric_SESSION_METRIC_ENTRY,
		insightsv1.SessionMetric_SESSION_METRIC_EXIT:
		return false
	}
	return false
}
