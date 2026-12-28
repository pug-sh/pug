package insights

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Only an hour that lies in the range as a whole counts.
func TestWholeHours(t *testing.T) {
	for _, tc := range []struct {
		name, tz, from, to string
		count              int
		first, last        string // the local time each starts at
	}{
		{"on the hour", "UTC", "2026-03-18 10:00", "2026-03-18 13:00", 3, "03-18 10:00", "03-18 12:00"},
		{"cut at both ends", "UTC", "2026-03-18 10:20", "2026-03-18 13:40", 2, "03-18 11:00", "03-18 12:00"},
		{"within one", "UTC", "2026-03-18 10:20", "2026-03-18 10:50", 0, "", ""},
		{"over a full hour's start", "UTC", "2026-03-18 10:20", "2026-03-18 11:50", 0, "", ""},
		{"a zone 45 minutes off", "Asia/Kathmandu", "2026-03-18 00:00", "2026-03-19 00:00", 24, "03-18 00:00", "03-18 23:00"},
		{"the clocks go forward", "America/New_York", "2026-03-08 00:00", "2026-03-09 00:00", 23, "03-08 00:00", "03-08 23:00"},
		{"the clocks go back", "America/New_York", "2026-11-01 00:00", "2026-11-02 00:00", 25, "11-01 00:00", "11-01 23:00"},
		// Its clocks go back by half an hour, so the day's hours start at half past from then on.
		{"half an hour back", "Australia/Lord_Howe", "2026-04-05 00:00", "2026-04-06 00:00", 25, "04-05 00:00", "04-05 23:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := zone(t, tc.tz)
			at := func(s string) time.Time {
				t.Helper()
				v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			hours := wholeHours(at(tc.from), at(tc.to))
			if len(hours) != tc.count {
				t.Fatalf("%d hours, want %d: %v", len(hours), tc.count, hours)
			}
			if tc.count == 0 {
				return
			}
			if got := hours[0].Format("01-02 15:04"); got != tc.first {
				t.Errorf("the first is %s, want %s", got, tc.first)
			}
			if got := hours[len(hours)-1].Format("01-02 15:04"); got != tc.last {
				t.Errorf("the last is %s, want %s", got, tc.last)
			}
		})
	}
}

// The app ends a range on its last millisecond, and the hour that ends there counts. The clock itself is
// taken at its word: an hour with a millisecond left isn't over.
func TestCountedHours(t *testing.T) {
	const week = 7 * 24
	for _, tc := range []struct {
		name, tz, to, now string
		count             int
	}{
		{"on the hour", "Asia/Kolkata", "2026-03-23 00:00:00", "2026-04-10 00:00:00", week},
		{"the app's end", "Asia/Kolkata", "2026-03-22 23:59:59.999", "2026-04-10 00:00:00", week},
		{"the app's end in a zone 45 minutes off", "Asia/Kathmandu", "2026-03-22 23:59:59.999", "2026-04-10 00:00:00", week},
		{"two milliseconds early", "Asia/Kathmandu", "2026-03-22 23:59:59.998", "2026-04-10 00:00:00", week - 1},
		{"just over", "Asia/Kathmandu", "2026-03-22 23:59:59.999", "2026-03-23 00:00:00", week},
		{"a millisecond left", "Asia/Kathmandu", "2026-03-22 23:59:59.999", "2026-03-22 23:59:59.999", week - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := func(s string) time.Time {
				t.Helper()
				v, err := time.ParseInLocation("2006-01-02 15:04:05", s, zone(t, tc.tz))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			req := insightsv1.QueryRequest_builder{
				TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(at("2026-03-16 00:00:00")), To: timestamppb.New(at(tc.to))}.Build(),
				Timezone:  proto.String(tc.tz),
			}.Build()
			hours, err := countedHours(req, at(tc.now))
			if err != nil {
				t.Fatal(err)
			}
			if len(hours) != tc.count {
				t.Errorf("%d hours, want %d; the last is %v", len(hours), tc.count, hours[len(hours)-1])
			}
		})
	}
}

// Each square is the average of its own hours, and there are always 168 of them.
func TestWeekdayHours(t *testing.T) {
	// Three Wednesdays and Thursdays, the first Wednesday from 10:00 on.
	hours := wholeHours(march(4, 10, 0), march(6, 0, 0))
	hours = append(hours, wholeHours(march(11, 0, 0), march(13, 0, 0))...)
	hours = append(hours, wholeHours(march(18, 0, 0), march(20, 0, 0))...)
	counts := map[int64]float64{
		march(4, 10, 0).Unix(): 6, march(11, 10, 0).Unix(): 3, // and nothing on the 18th
		march(11, 9, 0).Unix():  5, // two Wednesdays have this hour
		march(19, 23, 0).Unix(): 1,
		march(20, 1, 0).Unix():  100, // an hour that isn't one of them
	}
	got := weekdayHours(hours, counts)
	if len(got) != 7*24 {
		t.Fatalf("%d squares", len(got))
	}
	for i, square := range got {
		if day, hour := int(square.GetWeekday()), int(square.GetHour()); day != i/24+1 || hour != i%24 {
			t.Fatalf("square %d is weekday %d, hour %d", i, day, hour)
		}
	}
	const wednesday, thursday = 2 * 24, 3 * 24
	for _, tc := range []struct {
		square, count int
		value         float64
	}{
		{wednesday + 10, 3, 3},
		{wednesday + 9, 2, 2.5},
		{wednesday + 11, 3, 0},
		{thursday + 23, 3, 1.0 / 3},
	} {
		s := got[tc.square]
		if int(s.GetHourCount()) != tc.count || !s.HasValue() || s.GetValue() != tc.value {
			t.Errorf("square %d is %v on average of %d (set: %v), want %v of %d", tc.square, s.GetValue(), s.GetHourCount(), s.HasValue(), tc.value, tc.count)
		}
	}
	// No Friday is in it, so there is no average, where 0 would say that nobody came.
	if friday := got[4*24+1]; friday.HasValue() || friday.GetHourCount() != 0 {
		t.Errorf("Friday 1:00 is %v of %d", friday.GetValue(), friday.GetHourCount())
	}
}

// The hour the clocks skip has one day fewer, and the one that comes twice one more.
func TestWeekdayHoursAsTheClocksChange(t *testing.T) {
	loc := zone(t, "America/New_York")
	day := func(month time.Month, day int) time.Time { return time.Date(2026, month, day, 0, 0, 0, 0, loc) }
	const sunday = 6 * 24
	for _, tc := range []struct {
		name             string
		from, to         time.Time
		hour             int
		count, otherwise int32
	}{
		{"skipped", day(3, 1), day(3, 23), 2, 3, 4},
		{"twice", day(10, 25), day(11, 9), 1, 4, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := weekdayHours(wholeHours(tc.from, tc.to), nil)
			for hour := range 24 {
				want := tc.otherwise
				if hour == tc.hour {
					want = tc.count
				}
				if n := got[sunday+hour].GetHourCount(); n != want {
					t.Errorf("%d Sundays have %d:00, want %d", n, hour, want)
				}
			}
		})
	}
}

// The counts come from the 30-minute rollup where it serves an hourly chart, and from events elsewhere.
func TestWeekdayHourQueryReads(t *testing.T) {
	total, users := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	india := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
	}.Build()
	for name, tc := range map[string]struct {
		choice  rollupChoice
		agg     insightsv1.AggregationType
		kind    string
		tz      string
		filters []*commonv1.PropertyFilter
		rollup  bool
	}{
		"events":              {choice: use30mRollup, agg: total, kind: "page_view", rollup: true},
		"people":              {choice: use30mRollup, agg: users, kind: "page_view", rollup: true},
		"a named zone":        {choice: use30mRollup, agg: total, kind: "page_view", tz: "Asia/Kolkata", rollup: true},
		"a zone off the grid": {choice: use30mRollup, agg: total, kind: "page_view", tz: "Asia/Kathmandu"},
		"a filter":            {choice: use30mRollup, agg: total, kind: "page_view", filters: []*commonv1.PropertyFilter{india}},
		"any event":           {choice: use30mRollup, agg: total},
		"no 30-minute rollup": {choice: useDailyRollup, agg: total, kind: "page_view"},
	} {
		t.Run(name, func(t *testing.T) {
			req := insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR.Enum(),
					Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
						Event: commonv1.EventFilter_builder{Kind: proto.String(tc.kind), Filters: tc.filters}.Build(), Aggregation: tc.agg.Enum(),
					}.Build()},
				}.Build(),
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(march(2, 0, 0)), To: timestamppb.New(march(16, 0, 0))}.Build(),
				Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				Timezone:    proto.String(tc.tz),
			}.Build()
			hours := wholeHours(march(2, 0, 0).In(zone(t, tc.tz)), march(16, 0, 0).In(zone(t, tc.tz)))
			sql, args, usedRollup, err := (&Executor{rollup: tc.choice}).hourCountsQuery("proj", req, hours, march(20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if usedRollup != tc.rollup || strings.Contains(sql, "FROM "+rollup30mTable) != tc.rollup || strings.Contains(sql, "FROM events") == tc.rollup {
				t.Errorf("rollup: %v, want %v:\n%s", usedRollup, tc.rollup, sql)
			}
			// More than the hours it needs would leave the answer as it is, and only take longer.
			var window []int64
			for _, arg := range args {
				if milli, ok := arg.(int64); ok {
					window = append(window, milli)
				}
			}
			if want := []int64{hours[0].UnixMilli(), hours[len(hours)-1].Add(time.Hour).UnixMilli()}; !slices.Equal(window, want) {
				t.Errorf("it reads %v, want %v:\n%s", window, want, sql)
			}
		})
	}
}
