package insights_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/usual"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// A chart's usual range goes by what the same chart says without one, over its own dates and over the days before.
func TestIntegration_UsualRangeOfAChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	clicksPerView := parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "", false, false)
	clicks := proto.CloneOf(clicksPerView.GetEvents()[0])
	clicks.GetEvent().SetKind("click")
	clicksPerView.SetEvents([]*insightsv1.EventQuery{clicksPerView.GetEvents()[0], clicks})
	for _, event := range clicksPerView.GetEvents() {
		event.SetHidden(true)
	}
	clicksPerView.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("B / A")}.Build()})
	sessions := func(metric insightsv1.SessionMetric) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Session:     insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
		}.Build()
	}
	metrics := []struct {
		name  string
		spec  *insightsv1.InsightQuerySpec
		count bool // whole ends, and 0 where the chart has nothing
	}{
		{"pageviews", parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "", false, false), true},
		{"visitors", parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, "", false, false), true},
		{"pageviews per visitor", parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, "", false, false), false},
		{"clicks per pageview", clicksPerView, false},
		{"sessions", sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), true},
		{"bounce rate", sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE), false},
	}

	const (
		byHour = insightsv1.Granularity_GRANULARITY_HOUR
		byDay  = insightsv1.Granularity_GRANULARITY_DAY
		byWeek = insightsv1.Granularity_GRANULARITY_WEEK
	)
	for _, c := range []struct {
		name          string
		server        func(*testing.T) *testutil.TestClickHouse
		by            insightsv1.Granularity
		tz, from, to  string
		before        string // the chart needs the days from here on
		first, last   string // the first and the last bucket that are over and whole
		points, fewer int    // how many have a range, and how many fewer when a bucket with nothing has no number
	}{
		// From 2 March, the 15th day, to 7 April. An average has none on the 5th, which has no visit.
		{"days", testutil.SetupClickHouseIST, byDay, "Asia/Kolkata", "2026-02-28 00:00", "2026-04-08 10:20", "2026-01-31 00:00", "2026-02-28 00:00", "2026-04-07 00:00", 37, 1},
		// New York's clocks skipped 2:00 on 8 March.
		{"hours", testutil.SetupClickHouseIST, byHour, "America/New_York", "2026-04-01 15:20", "2026-04-02 15:20", "2026-03-04 00:00", "2026-04-01 16:00", "2026-04-02 14:00", 23, 0},
		// The week of 16 February has the first visit and doesn't count, so six whole ones come before the last. With the 30-minute
		// rollup off, the daily one answers, whose days are UTC's only on a server in UTC.
		{"weeks", testutil.SetupClickHouse, byWeek, "UTC", "2026-03-23 00:00", "2026-04-13 08:00", "2026-01-19 00:00", "2026-03-23 00:00", "2026-04-06 00:00", 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ch := c.server(t)
			// The first visit is on 16 February, a Monday. There is none on 5 March by Kolkata's clock, nor from 6:00 to 9:00 on
			// 11 March by New York's.
			seedVisits(ctx, t, ch, "proj",
				insights.TimeWindow{From: utc(3, 4, 18, 30), To: utc(3, 5, 18, 30)},
				insights.TimeWindow{From: utc(3, 11, 10, 0), To: utc(3, 11, 13, 0)})
			loc, err := time.LoadLocation(c.tz)
			if err != nil {
				t.Fatal(err)
			}
			at := func(s string) time.Time {
				got, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			rule, step := usual.Days, func(from time.Time, days int) time.Time { return from.AddDate(0, 0, days) }
			if c.by == byWeek {
				rule, step = usual.Weeks, func(from time.Time, weeks int) time.Time { return from.AddDate(0, 0, 7*weeks) }
			}
			weekend := func(at time.Time) bool { return at.Weekday() == time.Saturday || at.Weekday() == time.Sunday }

			for _, m := range metrics {
				for setting, e := range map[string]*insights.Executor{
					"rollup off": insights.NewExecutor(ch.Conn), "rollup on": insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)),
				} {
					t.Run(m.name+"/"+setting, func(t *testing.T) {
						plain := insightsv1.QueryRequest_builder{Spec: m.spec, Granularity: c.by.Enum(), Timezone: proto.String(c.tz)}.Build()
						ask := func(req *insightsv1.QueryRequest) *insightsv1.TrendsResult {
							resp, err := insights.ExecuteQuery(ctx, e, "proj", req, at(c.to))
							if err != nil {
								t.Fatal(err)
							}
							return resp.GetTrends()
						}
						own, before := ask(over(plain, at(c.from), at(c.to))), ask(over(plain, at(c.before), at(c.first)))
						rows := [2]map[time.Time]float64{{}, {}} // of the first event and the second
						for _, s := range slices.Concat(before.GetSeries(), own.GetSeries()) {
							for _, p := range s.GetPoints() {
								if bucket := p.GetTime().AsTime(); slices.Contains(before.GetSeries(), s) || !bucket.Before(at(c.first)) {
									rows[s.GetEventIndex()][bucket] = p.GetValue()
								}
							}
						}
						number := func(bucket time.Time) (float64, bool) {
							n, ok := rows[0][bucket.UTC()]
							if len(m.spec.GetFormulas()) > 0 {
								return rows[1][bucket.UTC()] / n, n != 0
							}
							return n, ok || m.count
						}

						var want []*insightsv1.UsualRangePoint
						bucket, last, next := at(c.first), at(c.last), func(b time.Time) time.Time { return step(b, 1) }
						if c.by == byHour {
							next = func(b time.Time) time.Time { return b.Add(time.Hour) }
						}
						happened := func(day time.Time) bool { // or week
							for b := day; b.Before(step(day, 1)); b = next(b) {
								if n, ok := number(b); ok && n != 0 {
									return true
								}
							}
							return false
						}
						for ; !bucket.After(last); bucket = next(bucket) {
							if _, ok := number(bucket); !ok {
								continue
							}
							// The days before count from the first one with a number other than 0, and the weeks from the one after it.
							day := time.Date(bucket.Year(), bucket.Month(), bucket.Day(), 0, 0, 0, 0, loc)
							begins := step(day, -rule.Back)
							if c.by == byWeek {
								begins = step(begins, -1)
							}
							for begins.Before(day) && !happened(begins) {
								begins = step(begins, 1)
							}
							if c.by == byWeek {
								begins = step(begins, 1)
							}
							var near []usual.Past
							for back := 1; back <= rule.Back; back++ {
								past := step(bucket, -back)
								if n, ok := number(past); ok && !past.Before(begins) && past.Hour() == bucket.Hour() {
									near = append(near, usual.Past{Value: n, Weekend: weekend(past)})
								}
							}
							if low, high, ok := rule.Range(near, weekend(bucket), m.count); ok {
								want = append(want, insightsv1.UsualRangePoint_builder{
									Time: timestamppb.New(bucket), Low: proto.Float64(low), High: proto.Float64(high),
								}.Build())
							}
						}
						points := c.points
						if !m.count {
							points -= c.fewer
						}
						if len(want) != points {
							t.Fatalf("the test expects %d ranges, not %d", points, len(want))
						}

						req := over(plain, at(c.from), at(c.to))
						req.SetSpec(proto.CloneOf(m.spec))
						req.GetSpec().SetIncludeUsualRange(true)
						got := ask(req)
						if !slices.EqualFunc(got.GetSeries(), own.GetSeries(), func(a, b *insightsv1.TrendSeries) bool { return proto.Equal(a, b) }) {
							t.Errorf("the chart says %v, and without its usual range %v", got.GetSeries(), own.GetSeries())
						}
						if got.GetUsualRange().GetFailed() {
							t.Error("the usual range failed")
						}
						if points := got.GetUsualRange().GetPoints(); !slices.EqualFunc(points, want, func(a, b *insightsv1.UsualRangePoint) bool { return proto.Equal(a, b) }) {
							t.Errorf("usual ranges:\n%v, want\n%v", points, want)
						}
					})
				}
			}
		})
	}
}

// In a formula, a chart has a 0 for an average on a day when only the other event happened. Its line shows that number, so it has a
// range there as well.
func TestIntegration_UsualRangeOfAnAverageBesideACount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	var events []testutil.Event
	happens := func(kind string, at time.Time, custom map[string]string) {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: "proj", DistinctID: "ada", SessionID: uuid.NewString(), Kind: kind, Custom: custom, OccurTime: at,
		})
	}
	for day := range 31 {
		happens("page_view", utc(3, 1+day, 9, 0), nil)
		if day%5 != 0 {
			happens("purchase", utc(3, 1+day, 10, 0), map[string]string{"amount": "20"})
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	purchases, views := amounts("purchase", aggAvg), eventRow("page_view", aggTotal)
	purchases.SetHidden(true)
	views.SetHidden(true)
	resp, err := insights.ExecuteQuery(t.Context(), insights.NewExecutor(ch.Conn), "proj", insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType:       insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:            []*insightsv1.EventQuery{purchases, views},
			Formulas:          []*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A + B")}.Build()},
			IncludeUsualRange: proto.Bool(true),
		}.Build(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(utc(3, 30, 0, 0)), To: timestamppb.New(utc(4, 1, 0, 0))}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		Timezone:    proto.String("UTC"),
	}.Build(), utc(4, 1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var averages, ranges []string
	for _, s := range resp.GetTrends().GetSeries() {
		for _, p := range s.GetPoints() {
			if s.GetEventIndex() == 0 {
				averages = append(averages, fmt.Sprintf("%d: %v", p.GetTime().AsTime().Day(), p.GetValue()))
			}
		}
	}
	for _, p := range resp.GetTrends().GetUsualRange().GetPoints() {
		ranges = append(ranges, fmt.Sprintf("%d: %v to %v", p.GetTime().AsTime().Day(), p.GetLow(), p.GetHigh()))
	}
	if want := []string{"30: 20", "31: 0"}; !slices.Equal(averages, want) {
		t.Errorf("averages = %v, want %v", averages, want)
	}
	if want := []string{"30: 21 to 21", "31: 21 to 21"}; !slices.Equal(ranges, want) {
		t.Errorf("usual ranges = %v, want %v", ranges, want)
	}
}

// Nothing about an event that never happened is usual.
func TestIntegration_UsualRangeOfAnEmptyChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	spec := parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "", false, false)
	spec.SetIncludeUsualRange(true)
	resp, err := insights.ExecuteQuery(t.Context(), insights.NewExecutor(ch.Conn), "proj", insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(utc(3, 1, 0, 0)), To: timestamppb.New(utc(3, 8, 0, 0))}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		Timezone:    proto.String("UTC"),
	}.Build(), utc(3, 8, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetTrends()
	if !got.HasUsualRange() || len(got.GetUsualRange().GetPoints()) != 0 || got.GetUsualRange().GetFailed() || len(got.GetSeries()) != 0 {
		t.Errorf("answer = %v, want an empty usual range", got)
	}
}
