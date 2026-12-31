package insights

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Rollup30mServes reports whether ExecuteQuery, with the 30-minute rollup on,
// serves req from it. It runs the router ExecuteQuery runs, so a test fixture the
// router sends to raw events cannot pass as a rollup case.
func Rollup30mServes(req *insightsv1.QueryRequest, now time.Time) bool {
	sql, used, err := route(normalizeInclusiveEnd(req), now, use30mRollup)
	return err == nil && used && strings.Contains(sql, "FROM "+rollup30mTable)
}

// DailyRollupServes reports whether ExecuteQuery, with the 30-minute rollup off,
// serves req from the daily rollup.
func DailyRollupServes(req *insightsv1.QueryRequest, now time.Time) bool {
	sql, used, err := route(req, now, useDailyRollup)
	return err == nil && used && strings.Contains(sql, "FROM "+rollupTable)
}

// route runs req through its insight type's router, as ExecuteQuery does, and
// returns the SQL it built and whether a rollup serves it.
func route(req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (string, bool, error) {
	switch req.GetSpec().GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS:
		q, used, err := trendsQueryForExecution(req, "proj_123", now, choice)
		return q.SQL(), used, err
	case insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION:
		q, used, err := segmentationQueryForExecution(req, "proj_123", now, choice)
		return q.SQL(), used, err
	case insightsv1.InsightType_INSIGHT_TYPE_TOP_K:
		q, used, err := topKQueryForExecution(req, "proj_123", now, choice)
		return q.SQL(), used, err
	case insightsv1.InsightType_INSIGHT_TYPE_MAP:
		q, used, err := topKQueryForExecution(topKRequestForMap(req), "proj_123", now, choice)
		return q.SQL(), used, err
	case insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR:
		hours, err := countedHours(req, now)
		if err != nil {
			return "", false, err
		}
		sql, _, used, err := (&Executor{rollup: choice}).hourCountsQuery("proj_123", req, hours, now)
		return sql, used, err
	case insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED, insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION, insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS, insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE,
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST:
	}
	return "", false, fmt.Errorf("no router for %s", req.GetSpec().GetInsightType())
}

// ChartBuckets lists a chart's buckets in Go, and BucketExpr puts events in them in ClickHouse.
var ChartBuckets, BucketExpr = chartBuckets, bucketExpr

// RetentionTotalsQuery is the statement behind a retention chart that adds up, and RetentionSpendQuery the one
// for what was spent.
var RetentionTotalsQuery, RetentionSpendQuery = retentionTotalsQuery, retentionSpendQuery

// HowOftenQuery is the statement behind a how often report, and DrawnRanges writes its ranges as text.
var HowOftenQuery, DrawnRanges = howOftenQuery, drawn

// WindowCountsSQL is the statement CountWindows runs to count req's event in each of windows.
func WindowCountsSQL(e *Executor, projectID string, req *insightsv1.QueryRequest, windows []TimeWindow, now time.Time) (string, []any, error) {
	return e.windowCountsQuery(projectID, req, nil, windows, now)
}

// SetMaxRawRows holds one test's counts to n rows read from events.
func SetMaxRawRows(t *testing.T, n int) {
	old := maxRawRows
	maxRawRows = n
	t.Cleanup(func() { maxRawRows = old })
}

// SetMaxTimedTries has one test's funnels time n tries at most.
func SetMaxTimedTries(t *testing.T, n int64) {
	old := maxTimedTries
	maxTimedTries = n
	t.Cleanup(func() { maxTimedTries = old })
}

// QueryFunnelUserEvents returns the events of everybody in q's answer.
func (e *Executor) QueryFunnelUserEvents(ctx context.Context, projectID string, q FunnelTimingQuery) ([]FunnelUserEvents, error) {
	var users []FunnelUserEvents
	err := e.eachFunnelUser(ctx, projectID, q, func(u FunnelUserEvents) error {
		users = append(users, u)
		return nil
	})
	return users, err
}

// ComputeFunnelTiming times users as QueryFunnelTiming does those in its query's answer.
func ComputeFunnelTiming(users []FunnelUserEvents, kinds []string, windowSec int64, numBreakdowns int) ([]FunnelRow, error) {
	timing, err := newFunnelTiming(kinds, windowSec, numBreakdowns)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if err := timing.add(u); err != nil {
			return nil, err
		}
	}
	return timing.rows(), nil
}
