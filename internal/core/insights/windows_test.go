package insights

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Each window reads the table its chart reads, with only its partial buckets from events, and
// only a query that reads whole windows from events is held to a number of rows. CountDimensions
// reads each table once, whatever the number of windows, and CountWindows once a window.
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
	const limit = "max_rows_to_read = 20000000, read_overflow_mode = 'throw'"

	for name, tc := range map[string]struct {
		choice         rollupChoice
		req            *insightsv1.QueryRequest
		series         *SeriesValue
		rollup, events int // CountDimensions' reads of each
		windowRollups  int // and CountWindows' of the rollup
	}{
		"30-minute rollup":          {choice: use30mRollup, req: request(), rollup: 1, events: 1, windowRollups: 2},
		"a filter reads events":     {choice: use30mRollup, req: request(india), events: 1},
		"no 30-minute rollup":       {choice: useDailyRollup, req: request(), events: 1},
		"a series' own breakdown":   {choice: use30mRollup, req: request(), series: &SeriesValue{"$os", "iOS"}, events: 1, windowRollups: 2},
		"a series no rollup breaks": {choice: use30mRollup, req: request(), series: &SeriesValue{"plan", "pro"}, events: 1},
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
		})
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
