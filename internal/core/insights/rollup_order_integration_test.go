package insights

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationRollupTrendsRowsInOrder runs the daily rollup's statement for a
// chart of two events, on days apart and on one day together. The statement
// reads each event in a branch of a union, and ClickHouse applies an ORDER BY
// written after the last branch to that branch alone, so the rows come back by
// day, then event, only if the whole union is sorted.
func TestIntegrationRollupTrendsRowsInOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	const projectID = "proj_rollup_order"
	event := func(kind string, day int) testutil.Event {
		return testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "u1", Kind: kind,
			SessionID: uuid.NewString(), OccurTime: time.Date(2024, 1, day, 12, 0, 0, 0, time.UTC),
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn,
		event("signup", 1), event("purchase", 2), event("signup", 3), event("purchase", 3))

	req := rollupDayReq(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      eventQueries("signup", "purchase"),
	}.Build())
	q, used, err := trendsQueryForExecution(req, projectID, time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC), useDailyRollup)
	if err != nil {
		t.Fatalf("trendsQueryForExecution: %v", err)
	}
	if !used {
		t.Fatalf("the daily rollup doesn't serve the chart:\n%s", q.SQL())
	}
	rows, err := NewExecutor(ch.Conn).QueryTrends(t.Context(), projectID, q)
	if err != nil {
		t.Fatalf("QueryTrends: %v", err)
	}

	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = fmt.Sprintf("%s %s %g", r.Time.UTC().Format("Jan 2"), r.EventKind, r.Value)
	}
	if want := []string{"Jan 1 signup 1", "Jan 2 purchase 1", "Jan 3 purchase 1", "Jan 3 signup 1"}; !slices.Equal(got, want) {
		t.Errorf("rows %q, want %q:\n%s", got, want, q.SQL())
	}
}
