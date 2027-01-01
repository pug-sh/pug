package insights_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/insights"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// flat is a chart whose count stayed as it was.
var flat = insights.ValueCount{Count: 1, Baseline: 1}

func utc(month time.Month, day, hour, minute int) time.Time {
	return time.Date(2026, month, day, hour, minute, 0, 0, time.UTC)
}

func windowEvent(project, kind string, at time.Time, auto map[string]string) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: "u1", Kind: kind,
		SessionID: uuid.NewString(), Auto: auto, OccurTime: at,
	}
}

// countsReq is a trends chart of page_view's count, by day, with no window: the methods under
// test take theirs apart.
func countsReq(tz string, bots bool, breakdown string, filters ...*commonv1.PropertyFilter) *insightsv1.QueryRequest {
	spec := parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, breakdown, false, bots)
	if len(filters) > 0 {
		spec.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: filters}.Build()})
	}
	return insightsv1.QueryRequest_builder{
		Spec: spec, Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), Timezone: proto.String(tz),
	}.Build()
}

// ofPeople is req's chart counting who did its event, in place of how often it happened. Visitors
// without consent are in it only with cookieless.
func ofPeople(req *insightsv1.QueryRequest, cookieless bool) *insightsv1.QueryRequest {
	out := proto.CloneOf(req)
	out.GetSpec().GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
	out.GetSpec().SetIncludeCookieless(cookieless)
	return out
}

func over(req *insightsv1.QueryRequest, from, to time.Time) *insightsv1.QueryRequest {
	out := proto.CloneOf(req)
	out.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build())
	return out
}

// by is e done by the person id.
func by(id string, e testutil.Event) testutil.Event {
	e.DistinctID = id
	return e
}

func equals(property, value string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(value),
	}.Build()
}

// mergeEvents leaves one row of each event in events, so raw counts one that was stored twice
// once, and the rollups twice: reading the other source than the chart then changes the number.
func mergeEvents(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse) {
	t.Helper()
	if err := ch.Conn.Exec(ctx, "OPTIMIZE TABLE events FINAL"); err != nil {
		t.Fatalf("merge events: %v", err)
	}
}

// A window's count is the number its chart shows for it, of events or of people, whatever the
// zone, the rollups, the bot and cookieless settings or a filter: the chart and the count read the
// same table.
func TestIntegration_CountWindowsMatchTheChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)

	for _, z := range []struct {
		tz     string
		from   time.Time // its first local day
		rollup bool      // whether the 30-minute rollup serves the zone
	}{
		{"", utc(12, 1, 0, 0), true},
		{"Asia/Kolkata", utc(12, 1, 0, 0), true},
		{"Asia/Kathmandu", utc(12, 1, 0, 0), false}, // +5:45
		{"America/New_York", utc(10, 28, 0, 0), true},
	} {
		loc, err := time.LoadLocation(z.tz)
		if err != nil {
			t.Fatal(err)
		}
		project := "proj_" + cmp.Or(z.tz, "utc")
		from := time.Date(2026, z.from.Month(), z.from.Day(), 0, 0, 0, 0, loc)
		to := from.AddDate(0, 0, 8)
		var events []testutil.Event
		for d := range 8 {
			day, next := from.AddDate(0, 0, d), from.AddDate(0, 0, d+1)
			for i, at := range []time.Time{day, day.Add(time.Minute), day.Add(9*time.Hour + 10*time.Minute), next.Add(-time.Millisecond)} {
				auto := map[string]string{"$country": []string{"US", "IN"}[i%2]}
				if i == 1 {
					auto["$bot"] = "true"
				}
				for j := range 1 + d%3 {
					events = append(events, by(fmt.Sprintf("u%d", (i+j)%3), windowEvent(project, "page_view", at, auto)))
				}
				events = append(events, by(fmt.Sprintf("cookieless-%d", d), windowEvent(project, "page_view", at, auto)))
			}
			events = append(events, windowEvent(project, "click", day.Add(time.Hour), nil))
		}
		events = append(events, windowEvent("proj_other", "page_view", from.Add(time.Hour), nil))
		testutil.InsertEvents(ctx, t, ch.Conn, events...)
		testutil.InsertEvents(ctx, t, ch.Conn, events[2]) // an event stored twice, on the first day
		mergeEvents(ctx, t, ch)

		now := to.AddDate(0, 0, 3)
		windows := make([]insights.TimeWindow, 8)
		for d := range windows {
			windows[d] = insights.TimeWindow{From: from.AddDate(0, 0, d), To: from.AddDate(0, 0, d+1)}
		}
		for _, on := range []bool{true, false} {
			executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
			for _, bots := range []bool{false, true} {
				for _, filter := range []string{"", "US"} {
					for _, counts := range []string{"events", "people", "people, cookieless too"} {
						name := fmt.Sprintf("%s/rollup=%v/bots=%v/country=%s/%s", project, on, bots, filter, counts)
						t.Run(name, func(t *testing.T) {
							req := countsReq(z.tz, bots, "")
							if filter != "" {
								req = countsReq(z.tz, bots, "", equals("$country", filter))
							}
							if counts != "events" {
								req = ofPeople(req, counts != "people")
							}
							chart := over(req, from, to)
							if want := on && z.rollup && filter == ""; on && insights.Rollup30mServes(chart, now) != want {
								t.Fatalf("the 30-minute rollup serves the chart: %v, want %v", !want, want)
							}
							resp, err := insights.ExecuteQuery(ctx, executor, project, chart, now)
							if err != nil {
								t.Fatal(err)
							}
							bars := map[int64]int64{}
							for _, s := range resp.GetTrends().GetSeries() {
								for _, p := range s.GetPoints() {
									bars[p.GetTime().AsTime().Unix()] = int64(p.GetValue())
								}
							}
							got, err := executor.CountWindows(ctx, project, req, nil, windows, now)
							if err != nil {
								t.Fatal(err)
							}
							for d, w := range windows {
								if want := bars[w.From.Unix()]; got[d] != want || want == 0 {
									t.Errorf("day %d: counted %d, the chart shows %d", d+1, got[d], want)
								}
							}
						})
					}
				}
			}
		}
	}
}

// A filter by where sessions began keeps all that such a session did in a window, one from the evening before included, and
// nothing of the others. The chart shows the same, and so does the sum of every dimension.
func TestIntegration_CountWindowsBySession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	const project = "proj"
	now := utc(12, 20, 0, 0)
	days := make([]insights.TimeWindow, 5)
	var events []testutil.Event
	visit := func(person, first string, start time.Time) {
		session := uuid.NewString()
		for i, path := range []string{first, "/pricing", "/ad"} {
			e := by(person, windowEvent(project, "page_view", start.Add(time.Duration(i)*10*time.Minute), map[string]string{"$pathname": path}))
			e.SessionID = session
			events = append(events, e)
		}
	}
	for k := range days {
		from := utc(12, 15, 0, 0).AddDate(0, 0, -7*k)
		days[k] = insights.TimeWindow{From: from, To: from.AddDate(0, 0, 1)}
		for i := range k + 1 {
			visit(fmt.Sprintf("u%d", i), "/ad", from.Add(-5*time.Minute)) // two of its views are in the window
		}
		visit("u9", "/home", from.Add(2*time.Hour)) // none counts, though it sees /ad as well
		visit("u0", "/ad", days[k].To.Add(-15*time.Minute))
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	fromAd := equals("$pathname", "/ad")
	fromAd.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY)
	// An hour of the first day is asked for beside it, as the usual range of an hour is beside that of its day.
	windows := append(slices.Clone(days), insights.TimeWindow{From: days[0].From, To: days[0].From.Add(time.Hour)})
	for name, tc := range map[string]struct {
		req   *insightsv1.QueryRequest
		want  []int64
		total insights.ValueCount
	}{
		"events": {countsReq("", false, "", fromAd), []int64{4, 6, 8, 10, 12, 2}, insights.ValueCount{Count: 4, Baseline: 36}},
		"people": {ofPeople(countsReq("", false, "", fromAd), false), []int64{1, 2, 3, 4, 5, 1}, insights.ValueCount{Count: 1, Baseline: 14}},
	} {
		for _, on := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/rollup=%v", name, on), func(t *testing.T) {
				executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
				got, err := executor.CountWindows(ctx, project, tc.req, nil, windows, now)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("the windows count %v, want %v", got, tc.want)
				}
				for k, day := range days {
					resp, err := insights.ExecuteQuery(ctx, executor, project, over(tc.req, day.From, day.To), now)
					if err != nil {
						t.Fatal(err)
					}
					var shown int64
					for _, s := range resp.GetTrends().GetSeries() {
						for _, p := range s.GetPoints() {
							shown += int64(p.GetValue())
						}
					}
					if shown != tc.want[k] {
						t.Errorf("the chart shows %d for day %d, want %d", shown, k+1, tc.want[k])
					}
				}
				total, _, err := executor.CountDimensions(ctx, project, tc.req, nil, days[0], days[1:], nil, 5, 4, flat, now)
				if err != nil {
					t.Fatal(err)
				}
				if total != tc.total {
					t.Errorf("the dimensions' total is %+v, want %+v", total, tc.total)
				}
			})
		}
	}
}

// A chart with one series over every kind counts them all in a window, and by its dimensions, from events and from
// either rollup alike.
func TestIntegration_CountsOfEveryKindTogether(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	iOS, android := map[string]string{"$os": "iOS"}, map[string]string{"$os": "Android"}
	testutil.InsertEvents(ctx, t, ch.Conn,
		windowEvent("proj", "page_view", utc(12, 1, 10, 0), iOS),
		windowEvent("proj", "click", utc(12, 1, 10, 1), iOS),
		by("u2", windowEvent("proj", "click", utc(12, 1, 10, 2), android)),
		windowEvent("proj", "signup", utc(12, 2, 10, 0), iOS),
	)
	now := utc(12, 5, 0, 0)
	before, selected := insights.TimeWindow{From: utc(12, 1, 0, 0), To: utc(12, 2, 0, 0)}, insights.TimeWindow{From: utc(12, 2, 0, 0), To: utc(12, 3, 0, 0)}

	for _, c := range []struct {
		name string
		agg  insightsv1.AggregationType
		want insights.ValueCount // selected, and the day before
		byOS []insights.ValueCount
	}{
		{"events", aggTotal, insights.ValueCount{Count: 1, Baseline: 3}, []insights.ValueCount{{Value: "iOS", Count: 1, Baseline: 2}, {Value: "Android", Baseline: 1}}},
		{"people", aggUnique, insights.ValueCount{Count: 1, Baseline: 2}, []insights.ValueCount{{Value: "Android", Baseline: 1}, {Value: "iOS", Count: 1, Baseline: 1}}},
	} {
		for _, source := range []struct {
			name    string
			on      bool // the 30 minute rollup
			filters []*insightsv1.FilterGroup
		}{
			{"30m rollup", true, nil},
			{"daily rollup", false, nil},
			{"events", false, inFilter("$os", []string{"iOS", "Android"})}, // all of them, but no rollup serves a filter
		} {
			t.Run(c.name+"/"+source.name, func(t *testing.T) {
				req := countsReq("", false, "")
				req.GetSpec().SetEvents([]*insightsv1.EventQuery{together(eventRow("", c.agg))})
				req.GetSpec().SetFilterGroups(source.filters)
				chart, rollup := over(req, before.From, selected.To), source.filters == nil
				if daily, halfHour := insights.DailyRollupServes(chart, now), insights.Rollup30mServes(chart, now); daily != rollup || halfHour != rollup {
					t.Fatalf("the daily rollup serves the chart: %v, and the 30 minute one: %v, want %v", daily, halfHour, rollup)
				}
				executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(source.on))
				for _, req := range []*insightsv1.QueryRequest{req, withoutEmptyFilters(req)} {
					counts, err := executor.CountWindows(ctx, "proj", req, nil, []insights.TimeWindow{selected, before}, now)
					if err != nil {
						t.Fatalf("%v: %v", req, err)
					}
					if want := []int64{c.want.Count, c.want.Baseline}; !slices.Equal(counts, want) {
						t.Errorf("%v: windows: %v, want %v", req, counts, want)
					}
					total, dims, err := executor.CountDimensions(ctx, "proj", req, nil, selected, []insights.TimeWindow{before}, nil, 5, 5, c.want, now)
					if err != nil {
						t.Fatalf("%v: %v", req, err)
					}
					i := slices.IndexFunc(dims, func(d insights.DimensionCounts) bool { return d.Property == "$os" })
					if total != c.want || i < 0 || !slices.Equal(dims[i].Largest, c.byOS) {
						t.Errorf("%v: total %+v and dimensions %+v, want %+v and by $os %+v", req, total, dims, c.want, c.byOS)
					}
				}
			})
		}
	}
}

// Today's window ends at now, as its chart does, and yesterday's preset ends a millisecond
// before midnight, as the app sends it.
func TestIntegration_CountWindowsReadLiveAndClosedEndsAsTheChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	now := utc(12, 15, 10, 20)
	testutil.InsertEvents(ctx, t, ch.Conn,
		windowEvent("proj", "page_view", utc(12, 14, 23, 59).Add(59*time.Second+999*time.Millisecond), map[string]string{"$os": "iOS"}),
		windowEvent("proj", "page_view", utc(12, 15, 0, 0), nil),
		windowEvent("proj", "page_view", utc(12, 15, 10, 19), nil),
		windowEvent("proj", "page_view", utc(12, 8, 10, 19), nil), // a week ago, before the same point
		windowEvent("proj", "page_view", utc(12, 8, 10, 21), nil), // and after it
	)
	for _, on := range []bool{true, false} {
		executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
		req := countsReq("", false, "")
		closed := insights.TimeWindow{From: utc(12, 14, 0, 0), To: utc(12, 15, 0, 0).Add(-time.Millisecond)}
		today := insights.TimeWindow{From: utc(12, 15, 0, 0), To: now}
		weekAgo := insights.TimeWindow{From: utc(12, 8, 0, 0), To: utc(12, 8, 10, 20)}
		got, err := executor.CountWindows(ctx, "proj", req, nil, []insights.TimeWindow{closed, today, weekAgo}, now)
		if err != nil {
			t.Fatal(err)
		}
		var want []int64
		for _, w := range []insights.TimeWindow{closed, today, weekAgo} {
			resp, err := insights.ExecuteQuery(ctx, executor, "proj", over(req, w.From, w.To), now)
			if err != nil {
				t.Fatal(err)
			}
			n := int64(0)
			for _, s := range resp.GetTrends().GetSeries() {
				for _, p := range s.GetPoints() {
					n += int64(p.GetValue())
				}
			}
			want = append(want, n)
		}
		if !slices.Equal(got, want) || want[1] != 2 || want[2] != 1 {
			t.Errorf("rollup %v: counted %v, the charts show %v", on, got, want)
		}
		// One series is counted by dimension from events, and its window ends where the chart's does.
		total, _, err := executor.CountDimensions(ctx, "proj", req, &insights.SeriesValue{Property: "$os", Value: "iOS"},
			closed, []insights.TimeWindow{weekAgo}, nil, 5, 4, flat, now)
		if err != nil {
			t.Fatal(err)
		}
		if total.Count != want[0] {
			t.Errorf("rollup %v: the iOS series' total is %d, its chart shows %d", on, total.Count, want[0])
		}
	}
}

// dimensions are the properties every event rollup breaks an event down by, in their order.
var dimensions = []string{
	"$country", "$region", "$city", "$os", "$browser", "$device", "$platform",
	"$utmSource", "$utmMedium", "$utmCampaign",
	"$pathname", "$hostname", "$referrerDomain", "$channel", "$locale",
	"$screenSize", "$utmTerm", "$utmContent", "$browserVersion", "$osVersion",
}

// Every dimension's values add up to the total, to the event, and the values picked are the
// ones a plain count of the seeded events picks. People don't add up, as one can have several
// values, but each value's are the ones a plain count finds, a week at a time.
func TestIntegration_CountDimensionsAddUp(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	now := utc(12, 20, 0, 0)
	spans := map[string]func(week int) insights.TimeWindow{
		"whole days": func(k int) insights.TimeWindow {
			return insights.TimeWindow{From: utc(12, 15, 0, 0).AddDate(0, 0, -7*k), To: utc(12, 16, 0, 0).AddDate(0, 0, -7*k)}
		},
		"off the grid": func(k int) insights.TimeWindow {
			return insights.TimeWindow{From: utc(12, 15, 10, 10).AddDate(0, 0, -7*k), To: utc(12, 15, 15, 40).AddDate(0, 0, -7*k)}
		},
	}

	// Values' counts differ by week, and the odd ones tie, so the ranks are tested too.
	var events []testutil.Event
	for k := range 5 {
		for i := range 180 - 25*k {
			auto := map[string]string{
				"$country":  fmt.Sprintf("C%d", i%(7+k%2)),
				"$os":       []string{"iOS", "Android", "macOS"}[(i*(k+2)/5)%3],
				"$pathname": fmt.Sprintf("/p/%d", i%13),
				"$hostname": "shop.example",
			}
			if i%4 != 0 {
				auto["$city"] = fmt.Sprintf("City%d", i%9)
			}
			// The 77th and 78th come at 10:19 and 10:27, in the off-grid windows' first partial
			// bucket, which is read from events.
			if i%5 == 2 {
				auto["$bot"] = "true"
			}
			kind := "page_view"
			if i%10 == 8 {
				kind = "click"
			}
			at := utc(12, 15, 0, 3).AddDate(0, 0, -7*k).Add(time.Duration(i) * 8 * time.Minute)
			id := fmt.Sprintf("u%d", i%17)
			if i%6 == 0 {
				id = fmt.Sprintf("cookieless-c%d", i%5) // a count of events counts these
			}
			events = append(events, by(id, windowEvent("proj", kind, at, auto)))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, append(events, windowEvent("proj_other", "page_view", utc(12, 15, 12, 0), map[string]string{"$os": "BeOS"}))...)

	known := func(e testutil.Event) bool { return !strings.HasPrefix(e.DistinctID, "cookieless-") }
	for spanName, window := range spans {
		for _, tc := range []struct {
			name    string
			on      bool
			req     *insightsv1.QueryRequest
			series  *insights.SeriesValue
			matches func(testutil.Event) bool
		}{
			{"30-minute rollup", true, countsReq("", false, ""), nil, func(e testutil.Event) bool { return e.Auto["$bot"] == "" }},
			{"daily rollup or events", false, countsReq("", false, ""), nil, func(e testutil.Event) bool { return e.Auto["$bot"] == "" }},
			{"bots too", true, countsReq("", true, ""), nil, func(testutil.Event) bool { return true }},
			{"one country", true, countsReq("", false, "", equals("$country", "C2")), nil, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && e.Auto["$country"] == "C2"
			}},
			{"one series", true, countsReq("", false, ""), &insights.SeriesValue{Property: "$os", Value: "iOS"}, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && e.Auto["$os"] == "iOS"
			}},
			{"the series without the property", true, countsReq("", false, ""), &insights.SeriesValue{Property: "$city"}, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && e.Auto["$city"] == ""
			}},
			{"people, 30-minute rollup", true, ofPeople(countsReq("", false, ""), false), nil, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && known(e)
			}},
			{"people, daily rollup or events", false, ofPeople(countsReq("", false, ""), false), nil, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && known(e)
			}},
			{"people, cookieless too", true, ofPeople(countsReq("", false, ""), true), nil, func(e testutil.Event) bool { return e.Auto["$bot"] == "" }},
			{"people in one country", true, ofPeople(countsReq("", false, "", equals("$country", "C2")), false), nil, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && known(e) && e.Auto["$country"] == "C2"
			}},
			{"people in one series", true, ofPeople(countsReq("", false, ""), false), &insights.SeriesValue{Property: "$os", Value: "iOS"}, func(e testutil.Event) bool {
				return e.Auto["$bot"] == "" && known(e) && e.Auto["$os"] == "iOS"
			}},
		} {
			t.Run(spanName+"/"+tc.name, func(t *testing.T) {
				people := tc.req.GetSpec().GetEvents()[0].GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
				// adds reports whether e adds one to a value's count in window k: every event does, but
				// to people only the first of each.
				seen := map[string]bool{}
				adds := func(dim, value string, k int, e testutil.Event) bool {
					key := fmt.Sprint(dim, "|", value, "|", k, "|", e.DistinctID)
					again := seen[key]
					seen[key] = true
					return !people || !again
				}
				want := map[string]map[string]*insights.ValueCount{}
				var wantTotal insights.ValueCount
				for _, e := range events {
					if e.Kind != "page_view" || !tc.matches(e) {
						continue
					}
					for k := range 5 {
						if w := window(k); e.OccurTime.Before(w.From) || !e.OccurTime.Before(w.To) {
							continue
						}
						for _, dim := range dimensions {
							if want[dim] == nil {
								want[dim] = map[string]*insights.ValueCount{}
							}
							v := e.Auto[dim]
							if want[dim][v] == nil {
								want[dim][v] = &insights.ValueCount{Value: v}
							}
							switch {
							case !adds(dim, v, k, e):
							case k == 0:
								want[dim][v].Count++
							default:
								want[dim][v].Baseline++
							}
						}
						switch {
						case !adds("the whole", "", k, e):
						case k == 0:
							wantTotal.Count++
						default:
							wantTotal.Baseline++
						}
					}
				}
				if wantTotal.Count == 0 || wantTotal.Baseline == 0 {
					t.Fatalf("the fixture has nothing to count: %+v", wantTotal)
				}
				top := func(dim string, n int, by func(insights.ValueCount) float64) []insights.ValueCount {
					var vs []insights.ValueCount
					for _, v := range want[dim] {
						vs = append(vs, *v)
					}
					slices.SortFunc(vs, func(a, b insights.ValueCount) int {
						return cmp.Or(cmp.Compare(by(b), by(a)), cmp.Compare(a.Value, b.Value))
					})
					return vs[:min(n, len(vs))]
				}

				executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(tc.on))
				total, dims, err := executor.CountDimensions(ctx, "proj", tc.req, tc.series,
					window(0), []insights.TimeWindow{window(1), window(2), window(3), window(4)}, nil, 5, 4, flat, now)
				if err != nil {
					t.Fatal(err)
				}
				if total != wantTotal {
					t.Errorf("total = %+v, want %+v", total, wantTotal)
				}
				var names []string
				for _, d := range dims {
					names = append(names, d.Property)
					if got, want := d.Moved, top(d.Property, 5, func(v insights.ValueCount) float64 {
						return math.Abs(float64(v.Count) - float64(v.Baseline)/4)
					}); !slices.Equal(got, want) {
						t.Errorf("%s moved: %+v, want %+v", d.Property, got, want)
					}
					if got, want := d.Largest, top(d.Property, 4, func(v insights.ValueCount) float64 {
						return float64(v.Baseline)
					}); !slices.Equal(got, want) {
						t.Errorf("%s largest: %+v, want %+v", d.Property, got, want)
					}
				}
				if !slices.Equal(names, dimensions) {
					t.Errorf("dimensions %v, want %v", names, dimensions)
				}
				counts, err := executor.CountWindows(ctx, "proj", tc.req, tc.series,
					[]insights.TimeWindow{window(0), window(1), window(2), window(3), window(4)}, now)
				if err != nil {
					t.Fatal(err)
				}
				if counts[0] != total.Count || counts[1]+counts[2]+counts[3]+counts[4] != total.Baseline {
					t.Errorf("the windows count %v, the dimensions' total is %+v", counts, total)
				}
			})
		}
	}

	t.Run("no baseline", func(t *testing.T) {
		total, dims, err := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)).CountDimensions(ctx, "proj",
			countsReq("", false, ""), nil, spans["whole days"](0), nil, nil, 5, 4, flat, now)
		if err != nil || total.Count == 0 || total.Baseline != 0 || len(dims) != len(dimensions) {
			t.Errorf("total %+v, %d dimensions, err %v; want a count, no baseline and every dimension", total, len(dims), err)
		}
	})
	t.Run("no events", func(t *testing.T) {
		total, dims, err := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)).CountDimensions(ctx, "proj_empty",
			countsReq("", false, ""), nil, spans["whole days"](0), []insights.TimeWindow{spans["whole days"](1)}, nil, 5, 4, flat, now)
		if err != nil || total != (insights.ValueCount{}) || len(dims) != 0 {
			t.Errorf("total %+v, dimensions %v, err %v; want nothing", total, dims, err)
		}
	})
}

// A picked series' count is its bar's. The rollup counts an event stored twice both times, and
// events, once merged, only once: the count has to follow whichever the chart reads. Someone is one
// person either way.
func TestIntegration_SeriesCountsMatchTheirBar(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, kolkata)
	ios := windowEvent("proj", "page_view", from.Add(5*time.Hour), map[string]string{"$os": "iOS"})
	testutil.InsertEvents(ctx, t, ch.Conn, ios,
		by("u2", windowEvent("proj", "page_view", from.Add(6*time.Hour), map[string]string{"$os": "iOS"})),
		windowEvent("proj", "page_view", from.Add(7*time.Hour), map[string]string{"$os": "Android"}),
		windowEvent("proj", "page_view", from.Add(8*time.Hour), nil),
	)
	testutil.InsertEvents(ctx, t, ch.Conn, ios)
	mergeEvents(ctx, t, ch)

	now := from.AddDate(0, 0, 4)
	for _, on := range []bool{true, false} {
		for _, people := range []bool{false, true} {
			executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
			chart, req := countsReq("Asia/Kolkata", false, "$os"), countsReq("Asia/Kolkata", false, "")
			if people {
				chart, req = ofPeople(chart, false), ofPeople(req, false)
			}
			resp, err := insights.ExecuteQuery(ctx, executor, "proj", over(chart, from, from.AddDate(0, 0, 2)), now)
			if err != nil {
				t.Fatal(err)
			}
			bars := map[string]int64{}
			for _, s := range resp.GetTrends().GetSeries() {
				bars[s.GetBreakdown()["$os"]] = int64(s.GetPoints()[0].GetValue())
			}
			want := int64(2)
			if on && !people {
				want = 3
			}
			if bars["iOS"] != want {
				t.Fatalf("rollup %v, people %v: the iOS bar is %d, want %d", on, people, bars["iOS"], want)
			}
			for value, want := range bars {
				got, err := executor.CountWindows(ctx, "proj", req, &insights.SeriesValue{Property: "$os", Value: value},
					[]insights.TimeWindow{{From: from, To: from.AddDate(0, 0, 1)}}, now)
				if err != nil {
					t.Fatal(err)
				}
				if got[0] != want {
					t.Errorf("rollup %v, people %v: %q counts %d, its bar is %d", on, people, value, got[0], want)
				}
			}
		}
	}
}

// The rollup serves a window's whole half hours and events its two ends. Someone seen in all three is
// one person, though three events, and a week nobody came in has none.
func TestIntegration_SomeoneOnBothSidesOfAHalfHourCountsOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	page := func(id string, at time.Time) testutil.Event {
		return by(id, windowEvent("proj", "page_view", at, map[string]string{"$os": "iOS"}))
	}
	testutil.InsertEvents(ctx, t, ch.Conn,
		page("ann", utc(12, 15, 10, 12)), page("ann", utc(12, 15, 10, 45)), page("ann", utc(12, 15, 11, 35)),
		page("bob", utc(12, 15, 10, 50)), page("cookieless-c1", utc(12, 15, 10, 55)),
		page("ann", utc(12, 8, 10, 12)), page("ann", utc(12, 8, 10, 45)),
	)
	window := insights.TimeWindow{From: utc(12, 15, 10, 10), To: utc(12, 15, 11, 40)}
	weekAgo := insights.TimeWindow{From: utc(12, 8, 10, 10), To: utc(12, 8, 11, 40)}
	empty := insights.TimeWindow{From: utc(12, 1, 10, 10), To: utc(12, 1, 11, 40)}
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	for name, tc := range map[string]struct {
		req  *insightsv1.QueryRequest
		want insights.ValueCount
	}{
		"events":                 {countsReq("", false, ""), insights.ValueCount{Count: 5, Baseline: 2}},
		"people":                 {ofPeople(countsReq("", false, ""), false), insights.ValueCount{Count: 2, Baseline: 1}},
		"people, cookieless too": {ofPeople(countsReq("", false, ""), true), insights.ValueCount{Count: 3, Baseline: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			counts, err := executor.CountWindows(ctx, "proj", tc.req, nil, []insights.TimeWindow{window, weekAgo, empty}, utc(12, 20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(counts, []int64{tc.want.Count, tc.want.Baseline, 0}) {
				t.Errorf("counted %v, want %+v and an empty week", counts, tc.want)
			}
			total, dims, err := executor.CountDimensions(ctx, "proj", tc.req, nil, window, []insights.TimeWindow{weekAgo, empty}, nil, 5, 4, flat, utc(12, 20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if total != tc.want {
				t.Errorf("total %+v, want %+v", total, tc.want)
			}
			for _, d := range dims {
				if want := (insights.ValueCount{Value: "iOS", Count: tc.want.Count, Baseline: tc.want.Baseline}); d.Property == "$os" && !slices.Equal(d.Moved, []insights.ValueCount{want}) {
					t.Errorf("$os moved %+v, want %+v", d.Moved, want)
				}
			}
		})
	}
}

// Two weeks New York's clocks go back in are an hour longer than a query by the hour takes. Events
// in its two parts add up to the window's. Someone who came in both parts is in both numbers of
// people, and a segmentation by the day, which takes the whole window, has them once.
func TestIntegration_AWindowLongerThanAQueryTakes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	const tz = "America/New_York"
	loc, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatal(err)
	}
	from, to := time.Date(2026, 10, 25, 0, 0, 0, 0, loc), time.Date(2026, 11, 8, 0, 0, 0, 0, loc)
	if d := to.Sub(from); d != (14*24+1)*time.Hour {
		t.Fatalf("the window is %s long, so the case tests nothing", d)
	}
	testutil.InsertEvents(ctx, t, ch.Conn,
		by("ann", windowEvent("proj", "page_view", utc(10, 26, 9, 0), nil)),
		by("ann", windowEvent("proj", "page_view", utc(11, 5, 9, 0), nil)),
		by("bob", windowEvent("proj", "page_view", utc(11, 5, 10, 0), nil)),
	)
	meet, now := utc(11, 1, 12, 30), utc(11, 20, 0, 0)
	for _, on := range []bool{true, false} {
		executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
		for name, tc := range map[string]struct {
			req                *insightsv1.QueryRequest
			whole, first, last int64
		}{
			"events": {countsReq(tz, false, ""), 3, 1, 2},
			"people": {ofPeople(countsReq(tz, false, ""), false), 2, 1, 2},
		} {
			t.Run(fmt.Sprintf("%s/rollup=%v", name, on), func(t *testing.T) {
				total := func(gran insightsv1.Granularity, start, end time.Time) int64 {
					t.Helper()
					req := over(tc.req, start, end)
					req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
					req.SetGranularity(gran)
					resp, err := insights.ExecuteQuery(ctx, executor, "proj", req, now)
					if err != nil {
						t.Fatal(err)
					}
					return int64(resp.GetSegmentation().GetTotal())
				}
				hour, day := insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY
				counts, err := executor.CountWindows(ctx, "proj", tc.req, nil, []insights.TimeWindow{{From: from, To: to}}, now)
				if err != nil {
					t.Fatal(err)
				}
				got := []int64{counts[0], total(day, from, to), total(hour, from, meet), total(hour, meet, to)}
				if want := []int64{tc.whole, tc.whole, tc.first, tc.last}; !slices.Equal(got, want) {
					t.Errorf("the window, by the day and in two parts by the hour: %v, want %v", got, want)
				}
			})
		}
	}
}

// Someone who comes every week is one person in each of the weeks before, so a steady site's
// baseline is all of its weekly people. Someone who sees two pages is in both.
func TestIntegration_SomeoneWhoComesEveryWeek(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	var windows []insights.TimeWindow
	var events []testutil.Event
	for k := range 5 {
		from := utc(12, 15, 0, 0).AddDate(0, 0, -7*k)
		windows = append(windows, insights.TimeWindow{From: from, To: from.AddDate(0, 0, 1)})
		for i, path := range []string{"/", "/pricing", "/"} {
			events = append(events, by("ann", windowEvent("proj", "page_view", from.Add(time.Duration(i+1)*time.Hour), map[string]string{"$pathname": path, "$country": "IN"})))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	for name, req := range map[string]*insightsv1.QueryRequest{
		"rollup": countsReq("", false, ""),
		"events": countsReq("", false, "", equals("$country", "IN")),
	} {
		t.Run(name, func(t *testing.T) {
			executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
			total, dims, err := executor.CountDimensions(ctx, "proj", ofPeople(req, false), nil, windows[0], windows[1:], nil, 5, 4, flat, utc(12, 20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if want := (insights.ValueCount{Count: 1, Baseline: 4}); total != want {
				t.Errorf("total %+v, want %+v", total, want)
			}
			want := []insights.ValueCount{{Value: "/", Count: 1, Baseline: 4}, {Value: "/pricing", Count: 1, Baseline: 4}}
			if i := slices.IndexFunc(dims, func(d insights.DimensionCounts) bool { return d.Property == "$pathname" }); i < 0 || !slices.Equal(dims[i].Moved, want) {
				t.Errorf("dimensions %+v, want $pathname %+v", dims, want)
			}
		})
	}
}

// Five systems doubled and Linux stayed flat: Linux stands out, though neither the values that
// moved most nor the largest hold it. Each read finds it: the 30-minute rollup, the daily one, and
// events under a filter.
func TestIntegration_DimensionsStandout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	earlier := insights.TimeWindow{From: utc(12, 8, 0, 0), To: utc(12, 9, 0, 0)}
	later := insights.TimeWindow{From: utc(12, 15, 0, 0), To: utc(12, 16, 0, 0)}
	var events []testutil.Event
	for os, n := range map[string]int{"Android": 2, "ChromeOS": 2, "iOS": 2, "macOS": 2, "Windows": 2, "Linux": 1} {
		for i := range n {
			for _, w := range []insights.TimeWindow{earlier, later} {
				events = append(events, windowEvent("proj", "page_view", w.From.Add(time.Duration(i)*time.Hour), map[string]string{"$os": os, "$country": "IN"}))
			}
			if os != "Linux" {
				events = append(events, windowEvent("proj", "page_view", later.From.Add(time.Duration(n+i)*time.Hour), map[string]string{"$os": os, "$country": "IN"}))
			}
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	now := utc(12, 20, 0, 0)
	for name, tc := range map[string]struct {
		executor *insights.Executor
		req      *insightsv1.QueryRequest
	}{
		"30-minute rollup": {insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)), countsReq("", false, "")},
		"daily rollup":     {insights.NewExecutor(ch.Conn), countsReq("", false, "")},
		"events":           {insights.NewExecutor(ch.Conn), countsReq("", false, "", equals("$country", "IN"))},
	} {
		t.Run(name, func(t *testing.T) {
			_, dims, err := tc.executor.CountDimensions(ctx, "proj", tc.req, nil, later, []insights.TimeWindow{earlier}, nil, 5, 4, insights.ValueCount{Count: 21, Baseline: 11}, now)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(dims, func(d insights.DimensionCounts) bool { return d.Property == "$os" })
			if i < 0 {
				t.Fatalf("no $os in %+v", dims)
			}
			d := dims[i]
			linux := func(v insights.ValueCount) bool { return v.Value == "Linux" }
			if slices.ContainsFunc(slices.Concat(d.Moved, d.Largest), linux) {
				t.Fatalf("Linux is among %+v, so the case tests nothing", d)
			}
			if len(d.Standout) != 5 || d.Standout[0] != (insights.ValueCount{Value: "Linux", Count: 1, Baseline: 1}) {
				t.Errorf("standout %+v, want Linux first of 5", d.Standout)
			}
		})
	}
}

// Of values as far from the chart's change, the one that moved more stands out first, as the
// finding's lead is chosen: F, one event off as A to E are, moved 11 where they moved 2 or none.
// Five values that doubled, as the chart did, hold the values that moved most and the largest.
func TestIntegration_StandoutTiesGoToTheLargerChange(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	earlier := insights.TimeWindow{From: utc(12, 8, 0, 0), To: utc(12, 9, 0, 0)}
	later := insights.TimeWindow{From: utc(12, 15, 0, 0), To: utc(12, 16, 0, 0)}
	var events []testutil.Event
	add := func(os string, count, baseline int) {
		for w, n := range map[insights.TimeWindow]int{later: count, earlier: baseline} {
			for i := range n {
				events = append(events, windowEvent("proj", "page_view", w.From.Add(time.Duration(i)*time.Minute), map[string]string{"$os": os}))
			}
		}
	}
	add("A", 3, 1)
	add("B", 3, 1)
	add("C", 1, 1)
	add("D", 1, 1)
	add("E", 1, 1)
	add("F", 21, 10)
	for _, os := range []string{"V", "W", "X", "Y", "Z"} {
		add(os, 40, 20)
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	_, dims, err := executor.CountDimensions(ctx, "proj", countsReq("", false, ""), nil, later, []insights.TimeWindow{earlier}, nil, 5, 4, insights.ValueCount{Count: 2, Baseline: 1}, utc(12, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(dims, func(d insights.DimensionCounts) bool { return d.Property == "$os" })
	if i < 0 {
		t.Fatalf("no $os in %+v", dims)
	}
	d := dims[i]
	if slices.ContainsFunc(slices.Concat(d.Moved, d.Largest), func(v insights.ValueCount) bool { return v.Value == "F" }) {
		t.Fatalf("F is among %+v, so the case tests nothing", d)
	}
	want := []insights.ValueCount{
		{Value: "F", Count: 21, Baseline: 10}, {Value: "A", Count: 3, Baseline: 1}, {Value: "B", Count: 3, Baseline: 1},
		{Value: "C", Count: 1, Baseline: 1}, {Value: "D", Count: 1, Baseline: 1},
	}
	if !slices.Equal(d.Standout, want) {
		t.Errorf("standout %+v, want %+v", d.Standout, want)
	}
}

// A week from 10:10 meets the week before it inside a 30-minute bucket, which both read from
// events. Each event there belongs to one of them.
func TestIntegration_WindowsMeetInsideABucket(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	page := func(at time.Time, os string) testutil.Event {
		return windowEvent("proj", "page_view", at, map[string]string{"$os": os})
	}
	testutil.InsertEvents(ctx, t, ch.Conn,
		page(utc(12, 1, 10, 5), "before both"),
		page(utc(12, 1, 10, 15), "earlier"), page(utc(12, 8, 10, 5), "earlier"),
		page(utc(12, 8, 10, 15), "later"), page(utc(12, 15, 10, 5), "later"), page(utc(12, 10, 0, 0), "later"),
		page(utc(12, 15, 10, 15), "after both"),
	)
	later := insights.TimeWindow{From: utc(12, 8, 10, 10), To: utc(12, 15, 10, 10)}
	earlier := insights.TimeWindow{From: utc(12, 1, 10, 10), To: utc(12, 8, 10, 10)}
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	counts, err := executor.CountWindows(ctx, "proj", countsReq("", false, ""), nil, []insights.TimeWindow{later, earlier}, utc(12, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(counts, []int64{3, 2}) {
		t.Errorf("counted %v, want 3 in the later week and 2 in the earlier", counts)
	}
	_, dims, err := executor.CountDimensions(ctx, "proj", countsReq("", false, ""), nil, later, []insights.TimeWindow{earlier}, nil, 5, 4, flat, utc(12, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dims {
		if want := []insights.ValueCount{{Value: "later", Count: 3}, {Value: "earlier", Baseline: 2}}; d.Property == "$os" && !slices.Equal(d.Moved, want) {
			t.Errorf("$os moved %+v, want %+v", d.Moved, want)
		}
	}
}

// A week from a millisecond before 10:30 meets the week before it there. The chart reads an end a
// millisecond before the 30-minute grid as one on it, which would take the earlier week into the
// later one's first millisecond; it stops where the later week starts instead, so an event in
// that millisecond counts in the later week alone.
func TestIntegration_WindowsMeetAMillisecondBeforeTheGrid(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	page := func(at time.Time, os string) testutil.Event {
		return windowEvent("proj", "page_view", at, map[string]string{"$os": os})
	}
	meet := utc(12, 8, 10, 30).Add(-time.Millisecond)
	testutil.InsertEvents(ctx, t, ch.Conn,
		page(utc(12, 1, 10, 30), "earlier"), page(utc(12, 8, 10, 0), "earlier"), page(meet, "later"),
	)
	later := insights.TimeWindow{From: meet, To: meet.AddDate(0, 0, 7)}
	earlier := insights.TimeWindow{From: meet.AddDate(0, 0, -7), To: meet}
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	counts, err := executor.CountWindows(ctx, "proj", countsReq("", false, ""), nil, []insights.TimeWindow{later, earlier}, utc(12, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(counts, []int64{1, 2}) {
		t.Errorf("counted %v, want 1 in the later week and 2 in the earlier", counts)
	}
	_, dims, err := executor.CountDimensions(ctx, "proj", countsReq("", false, ""), nil, later, []insights.TimeWindow{earlier}, nil, 5, 4, flat, utc(12, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dims {
		if want := []insights.ValueCount{{Value: "earlier", Baseline: 2}, {Value: "later", Count: 1}}; d.Property == "$os" && !slices.Equal(d.Moved, want) {
			t.Errorf("$os moved %+v, want %+v", d.Moved, want)
		}
	}
}

// A week a finding leaves out still bounds the weeks it reads: the week before it stops where it
// starts, as when both were counted, so the event in that millisecond is in neither.
func TestIntegration_ALeftOutWindowStillBoundsTheOthers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	page := func(at time.Time, os string) testutil.Event {
		return windowEvent("proj", "page_view", at, map[string]string{"$os": os})
	}
	meet := utc(12, 8, 10, 30).Add(-time.Millisecond)
	testutil.InsertEvents(ctx, t, ch.Conn,
		page(utc(12, 1, 10, 30), "earlier"), page(utc(12, 8, 10, 0), "earlier"), page(meet, "left out"),
	)
	selected := insights.TimeWindow{From: meet.AddDate(0, 0, 7), To: meet.AddDate(0, 0, 14)}
	leftOut := insights.TimeWindow{From: meet, To: meet.AddDate(0, 0, 7)}
	earlier := insights.TimeWindow{From: meet.AddDate(0, 0, -7), To: meet}
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	total, dims, err := executor.CountDimensions(ctx, "proj", countsReq("", false, ""), nil, selected, []insights.TimeWindow{earlier}, []insights.TimeWindow{leftOut}, 5, 4, flat, utc(12, 30, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if total.Baseline != 2 {
		t.Errorf("baseline counted %d, want the earlier week's 2", total.Baseline)
	}
	for _, d := range dims {
		if want := []insights.ValueCount{{Value: "earlier", Baseline: 2}}; d.Property == "$os" && !slices.Equal(d.Moved, want) {
			t.Errorf("$os moved %+v, want %+v", d.Moved, want)
		}
	}
}

// Windows read from events are held to one number of rows together, and past it there is an
// error, never a count of what was read by then, even where the profile would allow that.
func TestIntegration_RawWindowsOverTheLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	insights.SetMaxRawRows(t, 10)
	if err := ch.Conn.Exec(ctx, "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	var windows []insights.TimeWindow
	for k := range 5 {
		from := utc(12, 15, 0, 0).AddDate(0, 0, -7*k)
		windows = append(windows, insights.TimeWindow{From: from, To: from.AddDate(0, 0, 1)})
		// An insert of their own, so each window reads its own part: ClickHouse counts every row
		// of a block it reads, matching or not.
		var events []testutil.Event
		for i := range 3 {
			events = append(events, windowEvent("proj", "page_view", from.Add(time.Duration(i)*time.Hour), map[string]string{"$country": "IN"}))
		}
		testutil.InsertEvents(ctx, t, ch.Conn, events...)
	}
	u, err := url.Parse(ch.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("read_overflow_mode", "break")
	u.RawQuery = q.Encode()
	conn, err := chdep.NewWriterPool(ctx, &chdep.Config{URL: u.String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	executor := insights.NewExecutor(conn, insights.WithRollup30m(true))
	req := countsReq("", false, "", equals("$country", "IN"))
	now := utc(12, 20, 0, 0)
	counts, err := executor.CountWindows(ctx, "proj", req, nil, windows[:1], now)
	if err != nil || !slices.Equal(counts, []int64{3}) {
		t.Fatalf("one window: %v, %v; want 3", counts, err)
	}
	if counts, err = executor.CountWindows(ctx, "proj", req, nil, windows, now); !errors.Is(err, insights.ErrTooManyRows) || counts != nil {
		t.Errorf("five windows: %v, %v; want ErrTooManyRows", counts, err)
	}
	total, dims, err := executor.CountDimensions(ctx, "proj", req, nil, windows[0], windows[1:], nil, 5, 4, flat, now)
	if !errors.Is(err, insights.ErrTooManyRows) || total != (insights.ValueCount{}) || dims != nil {
		t.Errorf("five windows' dimensions: %+v, %v, %v; want ErrTooManyRows", total, dims, err)
	}
}

// A figure's window starts and ends where it is told to, off the rollups' grid too, and an event at
// its very end is outside it. Over a window with nothing in it, a count and a sum are 0, and an
// average and a rate are none. So is an average of people when none it counts were there, and one of
// a property that no event has a number in. A median is none where an average is.
func TestIntegration_Total(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	from, to := utc(12, 1, 15, 20), utc(12, 2, 15, 20)
	event := func(who, kind string, at time.Time, amount string) testutil.Event {
		e := by(who, windowEvent("proj", kind, at, map[string]string{"$country": "IN"}))
		if amount != "" {
			e.Custom = map[string]string{"amount": amount}
		}
		return e
	}
	events := []testutil.Event{
		event("ann", "purchase", from.Add(-time.Millisecond), "1000"), // before
		event("ann", "purchase", from, "10"),
		event("bob", "purchase", from.Add(5*time.Minute), "20"),
		event("ann", "purchase", utc(12, 2, 9, 0), "30"),
		event("bob", "purchase", to.Add(-time.Millisecond), "40"),
		event("cat", "purchase", to, "1000"), // after
		event("ann", "page_view", utc(12, 2, 9, 1), ""),
		event("dan", "purchase", utc(11, 20, 9, 0), "0"),
		event(cookieless.IDPrefix+"eve", "purchase", utc(11, 21, 9, 0), ""),
		event("dan", "purchase", utc(11, 22, 9, 0), "free"),
		event("dan", "purchase", utc(11, 23, 9, 0), "inf"),
		event("dan", "purchase", utc(11, 23, 9, 1), "-inf"),
	}
	events[3].Auto["$country"] = "US"
	events[6].SessionID = events[3].SessionID // so one of four sessions didn't bounce
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	purchases := func(agg insightsv1.AggregationType, property string, filters ...*commonv1.PropertyFilter) *insightsv1.InsightQuerySpec {
		event := insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("purchase"), Filters: filters}.Build(), Aggregation: agg.Enum()}
		if property != "" {
			event.AggregationProperty = &property
		}
		if agg == aggPercentile {
			event.Percentile = proto.Float64(50)
		}
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: []*insightsv1.EventQuery{event.Build()}}.Build()
	}
	sessions := func(metric insightsv1.SessionMetric) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Session: insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
		}.Build()
	}
	const (
		count = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		mean  = insightsv1.AggregationType_AGGREGATION_TYPE_AVG
		least = insightsv1.AggregationType_AGGREGATION_TYPE_MIN
		most  = insightsv1.AggregationType_AGGREGATION_TYPE_MAX
		rate  = insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE
	)
	ofAnything := purchases(mean, "amount")
	ofAnything.GetEvents()[0].ClearEvent() // no filter, so events of any kind
	window := insights.TimeWindow{From: from, To: to}
	quiet := insights.TimeWindow{From: from.AddDate(0, 0, -7), To: to.AddDate(0, 0, -7)}
	hour := func(from time.Time) insights.TimeWindow {
		return insights.TimeWindow{From: from, To: from.Add(time.Hour)}
	}
	for name, tc := range map[string]struct {
		chart  *insightsv1.InsightQuerySpec
		window insights.TimeWindow
		want   float64
		none   bool // there is no figure
	}{
		"a count":                   {chart: purchases(count, ""), window: window, want: 4},
		"a count of nothing":        {chart: purchases(count, ""), window: quiet},
		"a filter":                  {chart: purchases(count, "", equals("$country", "IN")), window: window, want: 3},
		"people":                    {chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, ""), window: window, want: 2},
		"times a person":            {chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), window: window, want: 2},
		"times a person, of nobody": {chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), window: quiet, none: true},
		"times a person, of cookieless visitors": {
			chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""), window: hour(utc(11, 21, 9, 0)), none: true,
		},
		"a sum":                 {chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "amount"), window: window, want: 100},
		"a sum of nothing":      {chart: purchases(insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "amount"), window: quiet},
		"an average":            {chart: purchases(mean, "amount"), window: window, want: 25},
		"an average of 0":       {chart: purchases(mean, "amount"), window: hour(utc(11, 20, 9, 0))},
		"an average of nothing": {chart: purchases(mean, "amount"), window: quiet, none: true},
		"an average of events without the property": {chart: purchases(mean, "amount"), window: hour(utc(11, 21, 9, 0)), none: true},
		"an average of no numbers":                  {chart: purchases(mean, "amount"), window: hour(utc(11, 22, 9, 0)), none: true},
		"an average of any event":                   {chart: ofAnything, window: window, want: 25},
		"an average of any event, of nothing":       {chart: ofAnything, window: quiet, none: true},
		"the least, 0":                              {chart: purchases(least, "amount"), window: hour(utc(11, 20, 9, 0))},
		"the least of no numbers":                   {chart: purchases(least, "amount"), window: hour(utc(11, 22, 9, 0)), none: true},
		"the most, 0":                               {chart: purchases(most, "amount"), window: hour(utc(11, 20, 9, 0))},
		"the most of no numbers":                    {chart: purchases(most, "amount"), window: hour(utc(11, 22, 9, 0)), none: true},
		"a median":                                  {chart: purchases(aggPercentile, "amount"), window: window, want: 25},
		"a median of 0":                             {chart: purchases(aggPercentile, "amount"), window: hour(utc(11, 20, 9, 0))},
		"a median of nothing":                       {chart: purchases(aggPercentile, "amount"), window: quiet, none: true},
		"a median of no numbers":                    {chart: purchases(aggPercentile, "amount"), window: hour(utc(11, 22, 9, 0)), none: true},
		"a median of no finite number":              {chart: purchases(aggPercentile, "amount"), window: hour(utc(11, 23, 9, 0)), none: true},
		"a deviation of one number":                 {chart: purchases(aggStddev, "amount"), window: hour(utc(11, 20, 9, 0))},
		"a deviation of no numbers":                 {chart: purchases(aggStddev, "amount"), window: hour(utc(11, 22, 9, 0)), none: true},
		"different values":                          {chart: purchases(aggDistinct, "amount"), window: window, want: 4},
		"different values, a text":                  {chart: purchases(aggDistinct, "amount"), window: hour(utc(11, 22, 9, 0)), want: 1},
		"different values of nothing":               {chart: purchases(aggDistinct, "amount"), window: quiet},
		"an average the filter leaves nothing to": {
			chart: purchases(mean, "amount", equals("$country", "FR")), window: window, none: true,
		},
		"sessions":                    {chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), window: window, want: 4},
		"no sessions":                 {chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), window: quiet},
		"the bounce rate":             {chart: sessions(rate), window: window, want: 75},
		"a session that didn't leave": {chart: sessions(rate), window: hour(utc(12, 2, 9, 0))},
		"a bounce rate of nobody":     {chart: sessions(rate), window: quiet, none: true},
	} {
		for _, on := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/rollup=%v", name, on), func(t *testing.T) {
				req := insightsv1.QueryRequest_builder{Spec: tc.chart}.Build()
				before := proto.CloneOf(req)
				got, ok, err := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on)).Total(ctx, "proj", req, tc.window, to.AddDate(0, 0, 3))
				if err != nil {
					t.Fatal(err)
				}
				if got != tc.want || ok == tc.none {
					t.Errorf("total = %v, %v, want %v, %v", got, ok, tc.want, !tc.none)
				}
				if !proto.Equal(req, before) {
					t.Errorf("the request became %v", req)
				}
			})
		}
	}
}

// Days are the server's, so on a server in India one starts at 18:30 UTC.
func TestIntegration_DailyCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouseIST(t)
	testutil.InsertEvents(ctx, t, ch.Conn,
		windowEvent("proj", "page_view", utc(12, 12, 12, 0), nil), // before the span
		windowEvent("proj", "page_view", utc(12, 14, 18, 0), nil),
		windowEvent("proj", "page_view", utc(12, 14, 19, 0), map[string]string{"$bot": "true"}),
		windowEvent("proj", "page_view", utc(12, 15, 10, 0), nil),
		windowEvent("proj", "click", utc(12, 16, 10, 0), nil),
		windowEvent("proj_other", "page_view", utc(12, 16, 10, 0), nil),
		windowEvent("proj", "sign_up", utc(12, 16, 20, 0), nil), // on the day from 18:30
	)
	executor := insights.NewExecutor(ch.Conn)
	span := insights.TimeWindow{From: utc(12, 14, 0, 0), To: utc(12, 17, 0, 0)}
	got, err := executor.DailyCounts(ctx, "proj", "page_view", span)
	if err != nil {
		t.Fatal(err)
	}
	day := func(d int, n int64) insights.DayCount {
		return insights.DayCount{Day: insights.TimeWindow{From: utc(12, d-1, 18, 30), To: utc(12, d, 18, 30)}, Count: n}
	}
	same := func(a, b insights.DayCount) bool {
		return a.Day.From.Equal(b.Day.From) && a.Day.To.Equal(b.Day.To) && a.Count == b.Count
	}
	if want := []insights.DayCount{day(14, 1), day(15, 2)}; !slices.EqualFunc(got, want, same) {
		t.Errorf("page_view's days: %v, want %v", got, want)
	}
	if got, err = executor.DailyCounts(ctx, "proj", "", span); err != nil {
		t.Fatal(err)
	}
	if want := []insights.DayCount{day(14, 1), day(15, 2), day(16, 1), day(17, 1)}; !slices.EqualFunc(got, want, same) {
		t.Errorf("every event's days: %v, want %v", got, want)
	}
	// A span touches a day that starts before its end, by as little as a millisecond, and not
	// the day that starts at its end.
	for to, want := range map[time.Time][]insights.DayCount{
		utc(12, 16, 18, 30):                       nil,
		utc(12, 16, 18, 30).Add(time.Millisecond): {day(17, 1)},
	} {
		got, err := executor.DailyCounts(ctx, "proj", "sign_up", insights.TimeWindow{From: span.From, To: to})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got, want, same) {
			t.Errorf("sign_up's days to %v: %v, want %v", to, got, want)
		}
	}
}

// Nothing caps occur_time, so a device with a wrong clock dates events in the future, or before
// 1970, where the sort key has one minute for them all.
func TestIntegration_NewestEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	now := utc(12, 15, 12, 0)
	newest := now.Add(-5*time.Minute + 7*time.Millisecond)
	testutil.InsertEvents(ctx, t, ch.Conn,
		windowEvent("proj", "page_view", now.AddDate(0, 0, -3), nil),
		windowEvent("proj", "click", newest, nil),
		windowEvent("proj", "page_view", now.AddDate(0, 1, 0), nil),
		windowEvent("proj", "page_view", time.Date(1969, 12, 31, 12, 0, 0, 0, time.UTC), nil),
		windowEvent("proj_other", "page_view", now.Add(-time.Minute), nil),
	)
	executor := insights.NewExecutor(ch.Conn)
	if got, ok, err := executor.NewestEvent(ctx, "proj", now); err != nil || !ok || !got.Equal(newest) {
		t.Errorf("newest = %v, %v, %v; want %v", got, ok, err, newest)
	}
	if got, ok, err := executor.NewestEvent(ctx, "proj_empty", now); err != nil || ok {
		t.Errorf("a project without events: %v, %v, %v; want none", got, ok, err)
	}
}

// A finding's chart filtered by two lists of 1,000 ids counts five windows under the server's
// default max_query_size, as the 3 ids that have events do.
func TestIntegration_CountWindowsLongFilterLists(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)
	const project = "proj_long_filter_lists"
	ids := orderIDs(2000)
	matching := []string{ids[0], ids[999], ids[1500]}

	now := utc(12, 17, 0, 0)
	windows := make([]insights.TimeWindow, 5)
	var events []testutil.Event
	for i := range windows {
		to := now.AddDate(0, 0, -7*i)
		windows[i] = insights.TimeWindow{From: to.AddDate(0, 0, -1), To: to}
		// Window i holds i+1 events of the 3 ids, and one of an id on neither list.
		for j := range i + 2 {
			id := "other"
			if j <= i {
				id = matching[j%len(matching)]
			}
			e := windowEvent(project, "page_view", windows[i].From.Add(time.Duration(j)*time.Hour), nil)
			e.Custom = map[string]string{"order_id": id}
			events = append(events, e)
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	count := func(lists ...[]string) []int64 {
		t.Helper()
		filters := make([]*commonv1.PropertyFilter, len(lists))
		for i, values := range lists {
			filters[i] = commonv1.PropertyFilter_builder{
				Property: proto.String("order_id"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: values,
			}.Build()
		}
		req := countsReq("", false, "")
		req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_OR.Enum(), Filters: filters,
		}.Build()})
		counts, err := executor.CountWindows(ctx, project, req, nil, windows, now)
		if err != nil {
			t.Fatalf("CountWindows with %d lists: %v", len(lists), err)
		}
		return counts
	}
	want := []int64{1, 2, 3, 4, 5}
	if got := count(matching); !slices.Equal(got, want) {
		t.Fatalf("the 3 ids count %v, want %v", got, want)
	}
	if got := count(ids[:1000], ids[1000:]); !slices.Equal(got, want) {
		t.Errorf("the two lists of 1,000 ids count %v, want %v, as the 3 ids do", got, want)
	}
}

// countingConn adds up the rows that its queries read.
type countingConn struct {
	driver.Conn
	rows atomic.Uint64
}

func (c *countingConn) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	counted := clickhouse.WithProgress(func(p *clickhouse.Progress) { c.rows.Add(p.Rows) })
	return c.Conn.Query(clickhouse.Context(ctx, counted), sql, args...)
}

// CountWindows reads events once for all of its windows, and only the parts that one of them reaches into. A filter by where
// sessions began or ended looks those up once more, whichever number of windows there are, a day further on either side.
func TestIntegration_CountWindowsReadOnlyTheirSpans(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	if err := ch.Conn.Exec(ctx, "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	const project = "proj_window_spans"
	now := utc(12, 17, 0, 0)
	windows := make([]insights.TimeWindow, 5)
	for i := range windows {
		to := now.AddDate(0, 0, -7*i)
		windows[i] = insights.TimeWindow{From: to.AddDate(0, 0, -1), To: to}
		// Each insert makes a part of its own, so a row read is a part read.
		for _, at := range []time.Time{windows[i].From, windows[i].From.Add(-20 * time.Hour), windows[i].From.AddDate(0, 0, -3)} {
			testutil.InsertEvents(ctx, t, ch.Conn, windowEvent(project, "page_view", at, map[string]string{"$pathname": "/ad"}))
		}
	}

	bySession := equals("$pathname", "/ad")
	bySession.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY)
	for name, tc := range map[string]struct {
		filters []*commonv1.PropertyFilter
		want    uint64
	}{
		"by an event's own property":         {[]*commonv1.PropertyFilter{equals("$pathname", "/ad")}, 5},
		"by where a session began":           {[]*commonv1.PropertyFilter{bySession}, 5 + 10},
		"by where it began, asked for twice": {[]*commonv1.PropertyFilter{bySession, bySession}, 5 + 10},
	} {
		t.Run(name, func(t *testing.T) {
			// A plan doesn't show the look-up, which ClickHouse runs while it makes one.
			conn := &countingConn{Conn: ch.Conn}
			counts, err := insights.NewExecutor(conn).CountWindows(ctx, project, countsReq("", false, "", tc.filters...), nil, windows, now)
			if err != nil {
				t.Fatalf("CountWindows: %v", err)
			}
			if want := []int64{1, 1, 1, 1, 1}; !slices.Equal(counts, want) {
				t.Errorf("counts %v, want %v", counts, want)
			}
			if read := conn.rows.Load(); read != tc.want {
				t.Errorf("read %d parts, want %d", read, tc.want)
			}
		})
	}
}
