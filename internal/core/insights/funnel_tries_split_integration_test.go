package insights

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// stepEvents counts each step's events, and those of them that belong to no try, by a query of its own. A funnel by try
// counts them along with everything else, and has to come to the same.
func (e *Executor) stepEvents(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) ([]*insightsv1.FunnelStepEvents, error) {
	sql, args, err := stepEventsQuery(req, projectID, now)
	if err != nil {
		return nil, err
	}
	var all, skipped []int64
	if err := e.ch.eachRow(ctx, "query funnel step events", projectID, sql, args, func(rows driver.Rows) error {
		return rows.Scan(&all, &skipped)
	}); err != nil {
		return nil, err
	}
	steps := make([]*insightsv1.FunnelStepEvents, len(all))
	for i := range all {
		steps[i] = insightsv1.FunnelStepEvents_builder{
			EventCount:        proto.Int64(all[i]),
			SkippedEventCount: proto.Int64(skipped[i]),
		}.Build()
	}
	return steps, nil
}

func stepEventsQuery(req *insightsv1.QueryRequest, projectID string, now time.Time) (string, []any, error) {
	scan, err := newFunnelScan(req, projectID, now)
	if err != nil {
		return "", nil, err
	}
	stepExprs, stepArgs := scan.stepSQL()
	all, skipped := make([]string, len(stepExprs)), make([]string, len(stepExprs))
	for i, step := range stepExprs {
		all[i] = fmt.Sprintf("toInt64(countIf(%s))", step)
		skipped[i] = fmt.Sprintf("toInt64(countIf((%s) AND NOT (%s)))", step, scan.named.SQL())
	}
	return chq.NewQuery().
		SelectExpr("["+strings.Join(all, ", ")+"] AS all_events", stepArgs...).
		SelectExpr("["+strings.Join(skipped, ", ")+"] AS skipped_events", stepArgs...).
		From("events e").
		Where(scan.where...).
		WithQueryCache(analyticsCacheTTL).
		Build()
}

// Beyond a number of tries, the timed ones are a part of all of them together, not of each value's. The rest of the
// values has no times, and one that is called "$others" is part of it.
func TestIntegration_ASplitFunnelTimesAPartOfAllItsTries(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, conn := t.Context(), testutil.SetupClickHouse(t).Conn
	countries := []string{"IN", "US", "IN", "DE", "US", othersBucket}
	var events []testutil.Event
	for i := range 60 {
		seen := view("ada", countries[i%6], uuid.NewString(), storedNow.AddDate(0, 0, -1))
		if i%4 == 0 {
			events = append(events, seen) // in no try
			seen.EventID = uuid.NewString()
		}
		seen.Custom = map[string]string{"attempt_id": strconv.Itoa(i)}
		bought := seen
		bought.EventID, bought.Kind, bought.OccurTime = uuid.NewString(), "buy", seen.OccurTime.Add(time.Duration(i+1)*time.Second)
		events = append(events, seen, bought)
	}
	testutil.InsertEvents(ctx, t, conn, events...)

	SetMaxTimedTries(t, 20)
	want := map[string]string{"IN": "20, 20 []", "US": "20, 20 []", othersBucket: "20, 20 without times"}
	rows, err := conn.Query(ctx, `SELECT arrayElement(?, i % 6 + 1) AS country, arraySort(groupArray(toInt64(i + 1))) FROM
		(SELECT number AS i FROM numbers(60) ORDER BY cityHash64('ada', toString(i)) LIMIT 20) GROUP BY country`, countries)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var country string
		var seconds []int64
		if err := rows.Scan(&country, &seconds); err != nil {
			t.Fatal(err)
		}
		if country != "DE" {
			want[country] = strings.Replace(want[country], "[]", fmt.Sprint(seconds), 1)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	spec := everyInsight()["a split funnel"]
	spec.SetSameProperties([]string{"attempt_id"})
	spec.SetBreakdownLimit(3)
	req, executor := askAt(storedNow, spec), NewExecutor(conn)
	answer, err := ExecuteQuery(ctx, executor, "proj", req, storedNow)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, series := range answer.GetFunnel().GetSeries() {
		steps, times := series.GetSteps(), "without times"
		if steps[1].HasTiming() {
			times = fmt.Sprint(steps[1].GetTiming().GetSampleSeconds())
		}
		got[series.GetBreakdown()["$country"]] = fmt.Sprintf("%v, %v %s", steps[0].GetTotal(), steps[1].GetTotal(), times)
	}
	if !maps.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}

	counted, err := executor.stepEvents(ctx, "proj", req, storedNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := answer.GetFunnel().GetStepEvents(); !slices.EqualFunc(got, counted, func(a, b *insightsv1.FunnelStepEvents) bool { return proto.Equal(a, b) }) ||
		got[0].GetEventCount() != 75 || got[0].GetSkippedEventCount() != 15 {
		t.Errorf("the steps have the events %v, and counted by themselves %v, want 75 without 15 and 60 without 0", got, counted)
	}
}
