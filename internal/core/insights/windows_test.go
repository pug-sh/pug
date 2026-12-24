package insights

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Each window reads the table its chart reads, with only its partial buckets from events, and
// only a query that reads whole windows from events is held to a number of rows. CountDimensions
// reads each table once, whatever the number of windows, and CountWindows once a window. A chart of
// people reads as one of events does, and leaves cookieless visitors out of each read of a rollup
// unless it has them.
func TestWindowQueriesRead(t *testing.T) {
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC) }
	onGrid := TimeWindow{at(15, 12, 0), at(15, 13, 0)}
	offGrid := TimeWindow{at(8, 12, 10), at(8, 13, 40)}
	now := at(17, 0, 0)
	request := func(filters ...*commonv1.PropertyFilter) *insightsv1.QueryRequest {
		return insightsv1.QueryRequest_builder{
			Spec: insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
					Event: commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: filters}.Build(),
				}.Build()},
			}.Build(),
			Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
		}.Build()
	}
	india := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
	}.Build()
	people := func(req *insightsv1.QueryRequest, cookieless bool) *insightsv1.QueryRequest {
		req.GetSpec().GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
		req.GetSpec().SetIncludeCookieless(cookieless)
		return req
	}
	const limit = "max_rows_to_read = 20000000, read_overflow_mode = 'throw'"

	for name, tc := range map[string]struct {
		choice         rollupChoice
		req            *insightsv1.QueryRequest
		series         *SeriesValue
		rollup, events int  // CountDimensions' reads of each
		windowRollups  int  // and CountWindows' of the rollup
		known          bool // whether each read of the rollup leaves cookieless visitors out
	}{
		"30-minute rollup":          {choice: use30mRollup, req: request(), rollup: 1, events: 1, windowRollups: 2},
		"a filter reads events":     {choice: use30mRollup, req: request(india), events: 1},
		"no 30-minute rollup":       {choice: useDailyRollup, req: request(), events: 1},
		"a series' own breakdown":   {choice: use30mRollup, req: request(), series: &SeriesValue{"$os", "iOS"}, events: 1, windowRollups: 2},
		"a series no rollup breaks": {choice: use30mRollup, req: request(), series: &SeriesValue{"plan", "pro"}, events: 1},
		"people":                    {choice: use30mRollup, req: people(request(), false), rollup: 1, events: 1, windowRollups: 2, known: true},
		"people, cookieless too":    {choice: use30mRollup, req: people(request(), true), rollup: 1, events: 1, windowRollups: 2},
		"people under a filter":     {choice: use30mRollup, req: people(request(india), false), events: 1},
		"people in a series":        {choice: use30mRollup, req: people(request(), false), series: &SeriesValue{"$os", "iOS"}, events: 1, windowRollups: 2, known: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Executor{rollup: tc.choice}
			sql, _, err := e.dimensionCountsQuery("proj", tc.req, tc.series, onGrid, []TimeWindow{offGrid}, nil, 5, 4, ValueCount{Count: 1, Baseline: 1}, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(sql, "FROM "+rollup30mTable); got != tc.rollup {
				t.Errorf("CountDimensions reads the rollup %d times, want %d:\n%s", got, tc.rollup, sql)
			}
			if got := strings.Count(sql, "FROM events"); got != tc.events {
				t.Errorf("CountDimensions reads events %d times, want %d:\n%s", got, tc.events, sql)
			}
			if got, want := strings.Contains(sql, limit), tc.rollup == 0; got != want {
				t.Errorf("CountDimensions limits its rows: %v, want %v:\n%s", got, want, sql)
			}
			leftOut := map[bool]int{true: tc.rollup}[tc.known]
			if got := strings.Count(sql, "cookieless = ?"); got != leftOut {
				t.Errorf("CountDimensions leaves cookieless visitors out of %d reads of the rollup, want %d:\n%s", got, leftOut, sql)
			}

			sql, _, err = e.windowCountsQuery("proj", tc.req, tc.series, []TimeWindow{onGrid, offGrid}, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(sql, "FROM "+rollup30mTable); got != tc.windowRollups {
				t.Errorf("CountWindows reads the rollup %d times, want %d:\n%s", got, tc.windowRollups, sql)
			}
			if got, want := strings.Contains(sql, limit), tc.windowRollups == 0; got != want {
				t.Errorf("CountWindows limits its rows: %v, want %v:\n%s", got, want, sql)
			}
			leftOut = map[bool]int{true: tc.windowRollups}[tc.known]
			if got := strings.Count(sql, "cookieless = ?"); got != leftOut {
				t.Errorf("CountWindows leaves cookieless visitors out of %d reads of the rollup, want %d:\n%s", got, leftOut, sql)
			}
			// Its reads from events share one filtered read only under the limit; a rollup window's
			// partial buckets otherwise keep their spans in their own read of events.
			if got, want := strings.Contains(sql, "WITH filtered AS"), tc.windowRollups == 0; got != want {
				t.Errorf("CountWindows shares its read of events: %v, want %v:\n%s", got, want, sql)
			}
			if got := strings.Count(sql, "FROM events"); got != 1 {
				t.Errorf("CountWindows reads events %d times, want 1:\n%s", got, sql)
			}
		})
	}
}

// A filter keeps a chart off the rollups, so CountWindows reads each window from events. Its
// statement holds the filter once, in the rows the windows share, as a count of one window does:
// its SQL names the filter's property as often, and the filter adds as many args.
func TestWindowCountsHoldFilterOnce(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	windows := make([]TimeWindow, 5)
	for i := range windows {
		to := now.AddDate(0, 0, -7*i)
		windows[i] = TimeWindow{to.AddDate(0, 0, -1), to}
	}
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
	}
	request := func(values ...string) *insightsv1.QueryRequest {
		spec := insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build()},
		}.Build()
		if len(values) > 0 {
			spec.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
				Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
					Property: proto.String("order_id"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: values,
				}.Build()},
			}.Build()})
		}
		// Hours keep every window off the daily rollup, with the filter and without it.
		return insightsv1.QueryRequest_builder{Spec: spec, Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum()}.Build()
	}
	e := &Executor{rollup: useDailyRollup}
	count := func(req *insightsv1.QueryRequest, windows []TimeWindow) (string, int) {
		t.Helper()
		sql, args, err := e.windowCountsQuery("proj", req, nil, windows, now)
		if err != nil {
			t.Fatal(err)
		}
		return sql, len(args)
	}
	one, oneArgs := count(request(ids...), windows[:1])
	_, oneBareArgs := count(request(), windows[:1])
	five, fiveArgs := count(request(ids...), windows)
	_, fiveBareArgs := count(request(), windows)

	const key = "'order_id'"
	if got, want := strings.Count(five, key), strings.Count(one, key); want == 0 || got != want {
		t.Errorf("5 windows name the filter's property %d times, want %d, as one window does", got, want)
	}
	filterArgs := oneArgs - oneBareArgs
	if filterArgs < len(ids) {
		t.Fatalf("the filter adds %d args to one window, want at least its %d values", filterArgs, len(ids))
	}
	if got := fiveArgs - fiveBareArgs; got != filterArgs {
		t.Errorf("the filter adds %d args to 5 windows, want %d, as to one", got, filterArgs)
	}
}

// A filter only its builder can refuse is the caller's mistake, as it is on a chart.
func TestCountsRefuseAFilterTheirChartRefuses(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	day := TimeWindow{now.AddDate(0, 0, -1), now}
	req := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("purchase"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
					Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("lots"),
				}.Build()}}.Build(),
			}.Build()},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
	e := &Executor{} // refused before any query
	if _, err := e.CountWindows(t.Context(), "proj", req, nil, []TimeWindow{day}, now); !isInvalidQuery(err) {
		t.Errorf("CountWindows: %v, want an InvalidQueryError", err)
	}
	if _, _, err := e.CountDimensions(t.Context(), "proj", req, nil, day, nil, nil, 5, 4, ValueCount{Count: 1, Baseline: 1}, now); !isInvalidQuery(err) {
		t.Errorf("CountDimensions: %v, want an InvalidQueryError", err)
	}
}

func isInvalidQuery(err error) bool {
	_, ok := errors.AsType[*InvalidQueryError](err)
	return ok
}
