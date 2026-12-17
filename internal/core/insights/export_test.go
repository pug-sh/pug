package insights

import (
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
	sql, used, err := route(use30mRollup.queryWindow(req), now, use30mRollup)
	return err == nil && used && strings.Contains(sql, "FROM "+rollup30mTable)
}

// NumericRollup30mServes reports whether ExecuteQuery, with both 30-minute
// rollups on, serves req from the numeric one, through the router ExecuteQuery
// runs.
func NumericRollup30mServes(req *insightsv1.QueryRequest, now time.Time) bool {
	choice := use30mRollup | useNumericRollup
	sql, used, err := route(choice.queryWindow(req), now, choice)
	return err == nil && used && strings.Contains(sql, "FROM "+numericRollupTable)
}

// NumericRollupAloneServes reports whether ExecuteQuery, with only the numeric
// rollup on, serves req from it.
func NumericRollupAloneServes(req *insightsv1.QueryRequest, now time.Time) bool {
	sql, used, err := route(useNumericRollup.queryWindow(req), now, useNumericRollup)
	return err == nil && used && strings.Contains(sql, "FROM "+numericRollupTable)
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
	case insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED, insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION, insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS:
	}
	return "", false, fmt.Errorf("no router for %s", req.GetSpec().GetInsightType())
}

// SetMaxRawRows holds one test's counts to n rows read from events.
func SetMaxRawRows(t *testing.T, n int) {
	old := maxRawRows
	maxRawRows = n
	t.Cleanup(func() { maxRawRows = old })
}
