package insights_test

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// The count of one hour, day or week has the usual range that its chart draws there, and a series that of the chart filtered on it.
func TestIntegration_UsualOfWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	now := utc(4, 20, 0, 0)
	for _, c := range []struct {
		name         string
		server       func(*testing.T) *testutil.TestClickHouse
		by           insightsv1.Granularity
		tz, from, to string
		windows      int   // from from to to
		ranges       int   // how many of them have one
		asked        []int // the ones asked about, as each is a query over four weeks; all unless set
	}{
		// The first visit is on 16 February, so 2 March is the first with 14 days before it. 5 March has no visit.
		{"days", testutil.SetupClickHouseIST, insightsv1.Granularity_GRANULARITY_DAY, "Asia/Kolkata", "2026-02-27", "2026-03-09", 10, 7, nil},
		// New York's clocks skipped 2:00 on 8 March.
		{"hours", testutil.SetupClickHouseIST, insightsv1.Granularity_GRANULARITY_HOUR, "America/New_York", "2026-04-01", "2026-04-02", 24, 24, []int{2, 3, 13}},
		// The week of the first visit doesn't count, so six whole ones come before the last.
		{"weeks", testutil.SetupClickHouse, insightsv1.Granularity_GRANULARITY_WEEK, "UTC", "2026-03-23", "2026-04-13", 3, 1, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			ch := c.server(t)
			seedVisits(ctx, t, ch, "proj", insights.TimeWindow{From: utc(3, 4, 18, 30), To: utc(3, 5, 18, 30)})
			loc, err := time.LoadLocation(c.tz)
			if err != nil {
				t.Fatal(err)
			}
			at := func(s string) time.Time {
				got, err := time.ParseInLocation(time.DateOnly, s, loc)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			buckets := append(insights.ChartBuckets(c.by, at(c.from), at(c.to)), at(c.to))
			if len(buckets) != c.windows+1 {
				t.Fatalf("%d windows, want %d", len(buckets)-1, c.windows)
			}

			events, inUS := countsReq(c.tz, false, ""), countsReq(c.tz, false, "", equals("$country", "US"))
			events.SetGranularity(c.by)
			inUS.SetGranularity(c.by)
			people, peopleInUS := ofPeople(events, false), ofPeople(inUS, false)
			sessions := insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
				}.Build(),
				Granularity: c.by.Enum(),
				Timezone:    &c.tz,
			}.Build()
			byCountry := proto.CloneOf(sessions)
			byCountry.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
			for _, v := range []struct {
				name         string
				asked, chart *insightsv1.QueryRequest
				series       *insights.SeriesValue
				rollup       bool
			}{
				{"events", events, events, nil, false},
				{"events from the 30-minute table", events, events, nil, true},
				{"people", people, people, nil, false},
				{"people from the 30-minute table", people, people, nil, true},
				{"filtered", peopleInUS, peopleInUS, nil, false},
				{"a series", events, inUS, &insights.SeriesValue{Property: "$country", Value: "US"}, true},
				{"sessions, all countries together", byCountry, sessions, nil, false},
			} {
				t.Run(v.name, func(t *testing.T) {
					e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(v.rollup))
					chart := over(v.chart, at(c.from), at(c.to))
					chart.GetSpec().SetIncludeUsualRange(true)
					resp, err := insights.ExecuteQuery(ctx, e, "proj", chart, now)
					if err != nil {
						t.Fatal(err)
					}
					points := map[int64]*insightsv1.UsualRangePoint{}
					for _, p := range resp.GetTrends().GetUsualRange().GetPoints() {
						points[p.GetTime().GetSeconds()] = p
					}
					if len(points) != c.ranges {
						t.Fatalf("the chart has %d ranges, want %d", len(points), c.ranges)
					}
					for i, from := range buckets[:c.windows] {
						if c.asked != nil && !slices.Contains(c.asked, i) {
							continue
						}
						low, high, ok, err := e.UsualOfWindow(ctx, "proj", v.asked, v.series, insights.TimeWindow{From: from, To: buckets[i+1]}, now)
						if err != nil {
							t.Fatal(err)
						}
						if want := points[from.Unix()]; ok != (want != nil) || low != want.GetLow() || high != want.GetHigh() {
							t.Errorf("%s: %v to %v, %t; the chart has %v", from, low, high, ok, want)
						}
					}
				})
			}
		})
	}
}

// A busy project's days before can be more events than one count may read. Its count then goes out without a range.
func TestIntegration_UsualOfWindowPastTheRowLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	seedVisits(t.Context(), t, ch, "proj")
	e, req := insights.NewExecutor(ch.Conn), countsReq("UTC", false, "", equals("$country", "US"))
	has := func() bool {
		_, _, ok, err := e.UsualOfWindow(t.Context(), "proj", req, nil, insights.TimeWindow{From: utc(4, 1, 0, 0), To: utc(4, 2, 0, 0)}, utc(4, 20, 0, 0))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !has() {
		t.Fatal("the day has no usual range")
	}
	insights.SetMaxRawRows(t, 1000)
	if has() {
		t.Error("the day has a usual range past the limit")
	}

	// Without the filter the whole days come from a rollup, whatever buckets the chart has, if it has any.
	req = countsReq("UTC", false, "")
	for _, on := range []bool{false, true} {
		e = insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
		for _, by := range []insightsv1.Granularity{
			insightsv1.Granularity_GRANULARITY_UNSPECIFIED, insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY,
		} {
			req.SetGranularity(by)
			if !has() {
				t.Errorf("the day has no usual range on a chart by %s with the 30-minute table %t", by, on)
			}
		}
	}
}
