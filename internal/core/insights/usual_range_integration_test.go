package insights_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/usual"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// seedVisits gives a project about 1,300 visits a day from 16 February to 12 April 2026, but for the
// spans it was off. A visit is a session of 1 to 4 events, 9 minutes apart, by one of 5,000 people.
// Events are on whole minutes, so some fall on the very start and end of a range.
func seedVisits(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, project string, off ...insights.TimeWindow) {
	t.Helper()
	const days = 56
	var args []any
	on := []string{"1"}
	for _, span := range off {
		on = append(on, "NOT (at >= fromUnixTimestamp64Milli(toInt64(?), 'UTC') AND at < fromUnixTimestamp64Milli(toInt64(?), 'UTC'))")
		args = append(args, span.From.UnixMilli(), span.To.UnixMilli())
	}
	if err := ch.Conn.Exec(ctx, fmt.Sprintf(`
		INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot)
		SELECT generateUUIDv4(), '%s', visitor, if(page = 3, 'click', 'page_view'), session, at, country, bot
		FROM (
			SELECT
				concat(if(cityHash64(number, 1) %% 12 = 0, 'cookieless-', 'u'), toString(cityHash64(number, 2) %% 5000)) AS visitor,
				toUUID(concat('00000000-0000-0000-0000-', leftPad(toString(number), 12, '0'))) AS session,
				if(cityHash64(number, 3) %% 2 = 0, 'DE', 'US') AS country,
				cityHash64(number, 4) %% 40 = 0 AS bot,
				arrayJoin(range(1 + cityHash64(number, 5) %% 4)) AS page,
				toDateTime64('2026-02-16 00:00:00', 3, 'UTC') + toIntervalMinute(cityHash64(number, 6) %% %d + 9 * page) AS at
			FROM numbers(%d)
		) WHERE %s`, project, days*24*60, days*1300, strings.Join(on, " AND ")), args...); err != nil {
		t.Fatal(err)
	}
}

// usualRangeReq asks what is usual over [from, to) by the clock of tz.
func usualRangeReq(spec *insightsv1.InsightQuerySpec, tz string, from, to time.Time) *insightsv1.QueryRequest {
	spec = proto.CloneOf(spec)
	spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE)
	return insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
		Timezone:    proto.String(tz),
	}.Build()
}

// chartSays is what the chart says of req's event or sessions over [from, to): the number a
// segmentation gives.
func chartSays(ctx context.Context, t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest, from, to, now time.Time) float64 {
	t.Helper()
	r := over(req, from, to)
	r.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
	resp, err := insights.ExecuteQuery(ctx, e, project, r, now)
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetSegmentation().GetTotal()
}

// Passive events are in no visit, so they change nothing about what is usual, whether they come before a visit, during one, after
// it or at night, when nobody is there.
func TestIntegration_UsualRangeWithoutPassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	from, to := utc(3, 18, 0, 0), utc(3, 18, 15, 20)
	later := insights.TimeWindow{From: utc(3, 19, 0, 0), To: utc(4, 30, 0, 0)}
	seedVisits(ctx, t, ch, "without", later)
	seedVisits(ctx, t, ch, "with", later)
	if err := ch.Conn.Exec(ctx, `
		INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot)
		SELECT generateUUIDv4(1), 'with', visitor, 'notification_received', push.1, push.2, 'DE', bot
		FROM (
			SELECT any(distinct_id) AS visitor, any(bot) AS bot, min(occur_time) AS began, arrayJoin([
				(session_id, began - INTERVAL 70 MINUTE), (session_id, began + INTERVAL 1 MINUTE), (session_id, max(occur_time) + INTERVAL 20 MINUTE),
				(generateUUIDv4(2), toDateTime64(toStartOfDay(began, 'UTC'), 3, 'UTC') + INTERVAL 3 HOUR)
			]) AS push
			FROM events WHERE project_id = 'without' AND cityHash64(session_id) % 3 = 0 GROUP BY session_id
		)`); err != nil {
		t.Fatal(err)
	}

	spec := insightsv1.InsightQuerySpec_builder{
		Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
	}.Build()
	ask := func(project string) *insightsv1.UsualRangeResult {
		t.Helper()
		resp, err := insights.ExecuteQuery(ctx, insights.NewExecutor(ch.Conn), project, usualRangeReq(spec, "UTC", from, to), to.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetUsualRange()
	}
	want := ask("without")
	if !want.HasUsualTotal() || len(want.GetPoints()) != 16 {
		t.Fatalf("without passive events there is no usual range: %v", want)
	}
	if got := ask("with"); !proto.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

type hourBand struct{ low, high float64 }

// chartDraws is the usual range that the chart of req's event or sessions draws by the hour over [from, to).
func chartDraws(ctx context.Context, t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest, from, to, now time.Time) map[time.Time]hourBand {
	t.Helper()
	r := over(req, from, to)
	r.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
	r.GetSpec().SetIncludeUsualRange(true)
	resp, err := insights.ExecuteQuery(ctx, e, project, r, now)
	if err != nil || resp.GetTrends().GetUsualRange().GetFailed() {
		t.Fatalf("draw the chart's usual range: %v, %v", resp.GetTrends().GetUsualRange(), err)
	}
	bands := map[time.Time]hourBand{}
	for _, p := range resp.GetTrends().GetUsualRange().GetPoints() {
		bands[p.GetTime().AsTime()] = hourBand{p.GetLow(), p.GetHigh()}
	}
	return bands
}

// bandOfPart is what a chart's rule makes of [from, to), a part of an hour, by what the chart says of the same part on each
// of the 28 days before. The project had events on all of them.
func bandOfPart(ctx context.Context, t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest, from, to, now time.Time) hourBand {
	t.Helper()
	isWeekend := func(at time.Time) bool { return at.Weekday() == time.Saturday || at.Weekday() == time.Sunday }
	var parts []insights.TimeWindow
	for back := 1; back <= 28; back++ {
		parts = append(parts, insights.TimeWindow{From: from.AddDate(0, 0, -back), To: to.AddDate(0, 0, -back)})
	}
	counts := make([]int64, len(parts))
	if req.GetSpec().HasSession() {
		for i, part := range parts {
			counts[i] = int64(chartSays(ctx, t, e, project, req, part.From, part.To, now))
		}
	} else {
		r := over(req, from, to)
		r.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
		var err error
		if counts, err = e.CountWindows(ctx, project, r, nil, parts, now); err != nil {
			t.Fatal(err)
		}
	}
	var near []usual.Past
	for i, part := range parts {
		near = append(near, usual.Past{Value: float64(counts[i]), Weekend: isWeekend(part.From)})
	}
	low, high, ok := usual.Days.Range(near, isWeekend(from), true)
	if !ok {
		t.Fatalf("%s has no usual range", from)
	}
	return hourBand{low, high}
}

func middle(values []float64) float64 {
	slices.Sort(values)
	return (values[(len(values)-1)/2] + values[len(values)/2]) / 2
}

// A usual range says what the chart says. Its usual total is the middle one of the chart's on the past days, which are written
// out for each case. An hour's band is the one that the chart draws there, and for an hour that the range cuts, the one that
// the same rule makes of the same part of the days before.
func TestIntegration_UsualRangeMatchesChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouseIST(t)
	seedVisits(ctx, t, ch, "proj")
	seedVisits(ctx, t, ch, "proj_outages",
		insights.TimeWindow{From: utc(3, 11, 10, 0), To: utc(3, 11, 13, 0)},
		insights.TimeWindow{From: utc(3, 5, 0, 0), To: utc(3, 6, 0, 0)})

	users := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	pageviews := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	fromGermany := func(spec *insightsv1.InsightQuerySpec) *insightsv1.InsightQuerySpec {
		spec.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{
			commonv1.PropertyFilter_builder{
				Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("DE"),
			}.Build(),
		}}.Build()})
		return spec
	}
	sessions := func() *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			Session: insightsv1.SessionQuery_builder{
				Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
				Scope:  commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build(),
		}.Build()
	}
	type metric struct {
		name   string
		spec   *insightsv1.InsightQuerySpec
		rollup bool // whether to ask with the 30-minute rollup too
	}
	visitorsOnRollup := metric{"visitors", parityTrendsSpec(users, "", false, false), true}
	every := []metric{
		visitorsOnRollup,
		{"visitors with cookieless and bots", parityTrendsSpec(users, "", true, true), true},
		{"visitors from Germany", fromGermany(parityTrendsSpec(users, "", false, false)), false},
		{"pageviews", parityTrendsSpec(pageviews, "", false, false), true},
		{"pageviews from Germany", fromGermany(parityTrendsSpec(pageviews, "", false, false)), false},
		{"sessions", sessions(), false},
		{"sessions from Germany", fromGermany(sessions()), false},
	}

	weekdays := []int{1, 2, 5, 6, 7, 8, 9, 12, 13, 14} // before a Wednesday
	weekends := []int{1, 7, 8, 14, 15, 21, 22, 28}     // before a Sunday
	for _, tc := range []struct {
		name, project, tz, from, to string
		days                        []int // how many days back the total's past days lie
		bands                       int   // how many hours have one
		metrics                     []metric
	}{
		{
			name: "Wednesday until 15:20", project: "proj", tz: "Asia/Kolkata",
			from: "2026-03-18 00:00:00", to: "2026-03-18 15:20:00",
			days: weekdays, bands: 16, metrics: every,
		}, {
			// More than a day, so that each past window shares 18 minutes with the next.
			name: "Sunday 15:00 to Monday 15:18", project: "proj", tz: "UTC",
			from: "2026-03-22 15:00:00", to: "2026-03-23 15:18:00",
			days: []int{7, 14, 21, 28}, bands: 25, metrics: every,
		}, {
			name: "a whole Sunday, ending as the app ends it", project: "proj", tz: "Europe/Helsinki",
			from: "2026-03-22 00:00:00", to: "2026-03-22 23:59:59.999",
			days: weekends, bands: 24, metrics: every[:1],
		}, {
			// The clocks went forward on Sunday 8 March, 7 days back, over 2:00.
			name: "a Sunday after the clocks changed", project: "proj", tz: "America/New_York",
			from: "2026-03-15 00:00:00", to: "2026-03-16 00:00:00",
			days:  []int{1, 7, 8, 14, 15, 21, 22}, // the first event is late on the 28th day back
			bands: 24, metrics: []metric{visitorsOnRollup, every[2]},
		}, {
			// Off from 10:00 to 13:00 7 days back, and all of the 13th day back.
			name: "a Wednesday after two outages", project: "proj_outages", tz: "UTC",
			from: "2026-03-18 00:00:00", to: "2026-03-18 15:20:00",
			days: []int{1, 2, 5, 6, 8, 9, 12, 14, 15, 16}, bands: 16,
			metrics: []metric{visitorsOnRollup, every[3], every[5]},
		}, {
			// 5:45 ahead of UTC, so no half hour of the rollup starts one of its hours.
			name: "a zone between two half hours", project: "proj", tz: "Asia/Kathmandu",
			from: "2026-03-18 00:00:00", to: "2026-03-18 15:20:00",
			days: weekdays, bands: 16, metrics: []metric{visitorsOnRollup},
		}, {
			name: "from 10:20 to 15:45:30.5", project: "proj", tz: "UTC",
			from: "2026-03-18 10:20:00", to: "2026-03-18 15:45:30.5",
			days: weekdays, bands: 6, metrics: []metric{every[0], every[3], every[5]},
		}, {
			// The chart leaves out the events of 10:20 sharp, and counts those of 15:45 sharp.
			name: "from half a millisecond past 10:20 to half a millisecond past 15:45", project: "proj", tz: "UTC",
			from: "2026-03-18 10:20:00.0005", to: "2026-03-18 15:45:00.0005",
			days: weekdays, bands: 6, metrics: []metric{every[0], every[3], every[5]},
		}, {
			// At 2:00 the clocks go back to 1:30, and from there on the chart's hours start at half past, which
			// they do on no other day. The 26th hour is Monday's first.
			name: "a Sunday whose clocks go back by half an hour", project: "proj", tz: "Australia/Lord_Howe",
			from: "2026-04-05 00:00:00", to: "2026-04-06 00:30:00",
			days: []int{7, 14, 21, 28}, bands: 3, metrics: []metric{visitorsOnRollup, every[5]},
		}, {
			name: "the Sunday after it", project: "proj", tz: "Australia/Lord_Howe",
			from: "2026-04-12 00:00:00", to: "2026-04-12 23:00:00",
			days: weekends, bands: 23, metrics: []metric{visitorsOnRollup, every[5]},
		},
	} {
		loc, err := time.LoadLocation(tc.tz)
		if err != nil {
			t.Fatal(err)
		}
		local := func(s string) time.Time {
			at, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc)
			if err != nil {
				t.Fatal(err)
			}
			return at
		}
		from, to := local(tc.from), local(tc.to)
		now := to.Add(time.Hour)
		for _, m := range tc.metrics {
			executors := map[string]*insights.Executor{"events": insights.NewExecutor(ch.Conn)}
			if m.rollup {
				executors["rollup"] = insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
			}
			for source, e := range executors {
				t.Run(strings.Join([]string{tc.name, m.name, source}, "/"), func(t *testing.T) {
					req := usualRangeReq(m.spec, tc.tz, from, to)
					resp, err := insights.ExecuteQuery(ctx, e, tc.project, req, now)
					if err != nil {
						t.Fatal(err)
					}
					got := resp.GetUsualRange()

					if total := chartSays(ctx, t, e, tc.project, req, from, to, now); total == 0 || got.GetTotal() != total {
						t.Errorf("total %v, the chart says %v", got.GetTotal(), total)
					}
					var totals []float64
					for _, day := range tc.days {
						totals = append(totals, chartSays(ctx, t, e, tc.project, req, from.AddDate(0, 0, -day), to.AddDate(0, 0, -day), now))
					}
					if want := middle(totals); !got.HasUsualTotal() || got.GetUsualTotal() != want {
						t.Errorf("usual total %v (set: %v), want %v, the middle one of %v", got.GetUsualTotal(), got.HasUsualTotal(), want, totals)
					}

					drawn := chartDraws(ctx, t, e, tc.project, req, from, to, now)
					var last time.Time
					for _, p := range got.GetPoints() {
						hour := p.GetTime().AsTime()
						if !hour.After(last) {
							t.Errorf("%s comes after %s", hour, last)
						}
						last = hour
						want, whole := drawn[hour]
						if !whole {
							// The range starts or ends within this hour.
							start, end := hour.In(loc), hour.Add(time.Hour).In(loc)
							if start.Before(from) {
								start = from
							}
							if end.After(to) {
								end = to
							}
							if end.Sub(start) >= time.Hour {
								t.Errorf("the chart draws nothing at %s", hour.In(loc))
							}
							want = bandOfPart(ctx, t, e, tc.project, req, start, end, now)
						}
						if band := (hourBand{p.GetLow(), p.GetHigh()}); band != want {
							t.Errorf("at %s the band is %v, want %v (as the chart draws it: %v)", hour.In(loc), band, want, whole)
						}
						delete(drawn, hour)
					}
					if len(drawn) > 0 || len(got.GetPoints()) != tc.bands {
						t.Errorf("%d hours have a band, want %d, and the chart draws %v too", len(got.GetPoints()), tc.bands, drawn)
					}
				})
			}
		}
	}
}

// The floor goes by the people in the 24 hours from the range's start, each once, however short the
// range is and whatever it counts, or by those hours' sessions.
func TestIntegration_UsualRangeFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	// Every day the same people view two pages, 9 hours apart, in two sessions.
	seed := func(project, prefix string, people int) {
		if err := ch.Conn.Exec(ctx, fmt.Sprintf(`
			INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot)
			SELECT generateUUIDv4(), '%s', concat('%s', toString(person)), 'page_view', generateUUIDv4(),
				toDateTime64('2026-03-02 00:00:00', 3, 'UTC') + toIntervalMinute(day * 1440 + (person * 7 + 540 * page) %% 1440), 'DE', 0
			FROM (SELECT number %% %[3]d AS person, intDiv(number, %[3]d) %% 17 AS day, intDiv(number, %[3]d * 17) AS page FROM numbers(%[3]d * 17 * 2))`,
			project, prefix, people)); err != nil {
			t.Fatal(err)
		}
	}
	seed("proj_500", "u", 500)
	seed("proj_499", "u", 499)
	seed("proj_499_and_cookieless", "u", 499)
	seed("proj_499_and_cookieless", "cookieless-", 20)

	users := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	pageviews := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	sessions := insightsv1.InsightQuerySpec_builder{
		Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
	}.Build()
	for _, tc := range []struct {
		project string
		name    string
		spec    *insightsv1.InsightQuerySpec
		want    bool
	}{
		{"proj_500", "visitors", parityTrendsSpec(users, "", false, false), true},
		{"proj_500", "pageviews", parityTrendsSpec(pageviews, "", false, false), true},
		{"proj_499", "visitors", parityTrendsSpec(users, "", false, false), false},
		{"proj_499", "pageviews", parityTrendsSpec(pageviews, "", false, false), false},
		{"proj_499", "sessions", sessions, true},
		{"proj_499_and_cookieless", "visitors", parityTrendsSpec(users, "", false, false), false},
		{"proj_499_and_cookieless", "pageviews", parityTrendsSpec(pageviews, "", false, false), false},
		{"proj_499_and_cookieless", "visitors with cookieless", parityTrendsSpec(users, "", true, false), true},
		{"proj_499_and_cookieless", "pageviews with cookieless", parityTrendsSpec(pageviews, "", true, false), true},
	} {
		for _, rollup := range []bool{false, true} {
			e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup))
			resp, err := insights.ExecuteQuery(ctx, e, tc.project, usualRangeReq(tc.spec, "UTC", utc(3, 18, 9, 0), utc(3, 18, 11, 0)), utc(3, 18, 11, 0))
			if err != nil {
				t.Fatal(err)
			}
			got := resp.GetUsualRange()
			if got.HasUsualTotal() != tc.want || (len(got.GetPoints()) == 2) != tc.want {
				t.Errorf("%s of %s (30-minute rollup: %v): usual total %v and %d bands, want them: %v",
					tc.name, tc.project, rollup, got.HasUsualTotal(), len(got.GetPoints()), tc.want)
			}
		}
	}
}

// An hour's band goes by the days of the calendar since the first one with something, as on the chart, also when the range starts
// later on the day than the first visitor came or the last one left.
func TestIntegration_UsualRangeBeginsWithADay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	exec := func(query string) {
		t.Helper()
		if err := ch.Conn.Exec(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// Every minute of the 16th of February, and of every other day from then on, somebody new views a page. On the days between
	// it is every other minute, so half of the lowest day is the low end of a band, and a day with nobody shows there.
	seed := func(project, when string) {
		exec(fmt.Sprintf(`
			INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot)
			SELECT generateUUIDv4(), '%s', concat('u', toString(number)), 'page_view', generateUUIDv4(),
				toDateTime64('2026-02-16 00:00:00', 3, 'UTC') + toIntervalMinute(number) AS at, 'DE', 0
			FROM numbers(33 * 1440)
			WHERE (intDiv(number, 1440) %% 2 = 0 OR number %% 2 = 0) AND %s`, project, when))
	}
	const sinceTheMorningOfTheFifth = "at >= '2026-03-05 09:00:00'"
	seed("new", sinceTheMorningOfTheFifth)
	seed("new, after one without a cookie", sinceTheMorningOfTheFifth)
	seed("new, after one taken back", sinceTheMorningOfTheFifth)
	seed("quiet evening", "NOT (at >= '2026-02-18 15:00:00' AND at < '2026-02-19 00:00:00')")
	cookieless := windowEvent("new, after one without a cookie", "page_view", utc(3, 4, 9, 5), nil)
	cookieless.DistinctID = "cookieless-1"
	testutil.InsertEvents(ctx, t, ch.Conn, cookieless, windowEvent("new, after one taken back", "page_view", utc(3, 4, 9, 5), nil))
	exec(`INSERT INTO dashboard_event_rollup_30m (project_id, bucket, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT project_id, bucket, kind, dim_name, dim_value, cookieless, bot, -1
		FROM dashboard_event_rollup_30m
		WHERE project_id = 'new, after one taken back' AND toDate(bucket, 'UTC') = '2026-03-04'`)

	lines := map[string]*insightsv1.InsightQuerySpec{
		"visitors":  parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, "", false, false),
		"pageviews": parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "", false, false),
		"sessions": insightsv1.InsightQuerySpec_builder{
			Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
		}.Build(),
	}
	for _, tc := range []struct {
		project, line string
		day           int // of March
		bands         int
	}{
		{"new", "visitors", 18, 0},
		{"new", "visitors", 19, 1},
		{"new", "sessions", 18, 0},
		{"new", "sessions", 19, 1},
		{"new, after one without a cookie", "visitors", 18, 0},
		{"new, after one without a cookie", "pageviews", 18, 1},
		{"new, after one taken back", "pageviews", 18, 0},
		{"quiet evening", "visitors", 18, 1},
		{"quiet evening", "sessions", 18, 1},
	} {
		for _, rollup := range []bool{false, true} {
			if !rollup && tc.project == "new, after one taken back" {
				continue // only the rollup has corrections
			}
			e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup))
			from, to := utc(3, tc.day, 15, 0), utc(3, tc.day, 16, 0)
			req := usualRangeReq(lines[tc.line], "UTC", from, to)
			resp, err := insights.ExecuteQuery(ctx, e, tc.project, req, to)
			if err != nil {
				t.Fatal(err)
			}
			got := map[time.Time]hourBand{}
			for _, p := range resp.GetUsualRange().GetPoints() {
				got[p.GetTime().AsTime()] = hourBand{p.GetLow(), p.GetHigh()}
			}
			if want := chartDraws(ctx, t, e, tc.project, req, from, to, to); !maps.Equal(got, want) || len(want) != tc.bands {
				t.Errorf("%s of %q on %d March (30-minute rollup: %v): bands %v, the chart draws %v, want %d",
					tc.line, tc.project, tc.day, rollup, got, want, tc.bands)
			}
		}
	}
}

// Whether an hour is busy, and whether nobody came in it, goes by its visitors, whatever the range counts. Every day one
// person views 12 pages at 9:05, and 600 people view one each at 10:10. In each project the last of the 3 weekdays that a
// usual total needs is another one: that person stayed away, which says nothing about tracking; or the 600 came at 10:25,
// after the part of the hour that the range compares, and before that only a cookieless visitor, whom the range doesn't
// count as one.
func TestIntegration_UsualRangeBrokenDaysGoByVisitors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	var events []testutil.Event
	view := func(project, visitor string, at time.Time) {
		e := windowEvent(project, "page_view", at, nil)
		e.DistinctID = visitor
		events = append(events, e)
	}
	for _, project := range []string{"proj_ordinary", "proj_away", "proj_late"} {
		for _, day := range []int{13, 16, 17} { // from Friday to Tuesday
			pages, others := 12, utc(3, day, 10, 10)
			if day == 17 && project == "proj_away" {
				pages = 0
			}
			if day == 17 && project == "proj_late" {
				view(project, "cookieless-1", others)
				others = utc(3, day, 10, 25)
			}
			for range pages {
				view(project, "regular", utc(3, day, 9, 5))
			}
			for i := range 600 {
				view(project, fmt.Sprint("u", i), others)
			}
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	for _, tc := range []struct {
		project string
		agg     insightsv1.AggregationType
		want    float64 // the usual total, 0 for none
	}{
		{"proj_ordinary", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, 612},
		{"proj_ordinary", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, 601},
		{"proj_away", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, 612},
		{"proj_away", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, 601},
		{"proj_late", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, 0},
		{"proj_late", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, 0},
	} {
		for _, rollup := range []bool{false, true} {
			e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup))
			req := usualRangeReq(parityTrendsSpec(tc.agg, "", false, false), "UTC", utc(3, 18, 9, 0), utc(3, 18, 10, 20))
			resp, err := insights.ExecuteQuery(ctx, e, tc.project, req, utc(3, 18, 10, 20))
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.GetUsualRange(); got.HasUsualTotal() != (tc.want > 0) || got.GetUsualTotal() != tc.want {
				t.Errorf("%s of %s (30-minute rollup: %v): usual total %v (set: %v), want %v", tc.agg, tc.project, rollup, got.GetUsualTotal(), got.HasUsualTotal(), tc.want)
			}
		}
	}
}

// A range that runs past now is compared up to now, and one that starts after it has only its total.
func TestIntegration_UsualRangeUpToNow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	seedVisits(ctx, t, ch, "proj")
	now := utc(3, 18, 15, 20)
	spec := parityTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, "", false, false)
	for _, rollup := range []bool{false, true} {
		e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup))
		ask := func(from, to time.Time) *insightsv1.UsualRangeResult {
			req := usualRangeReq(spec, "UTC", from, to)
			resp, err := insights.ExecuteQuery(ctx, e, "proj", req, now)
			if err != nil {
				t.Fatal(err)
			}
			got := resp.GetUsualRange()
			// Events dated after now count, as on the chart.
			if total := chartSays(ctx, t, e, "proj", req, from, to, now); total == 0 || got.GetTotal() != total {
				t.Errorf("30-minute rollup %v, %s to %s: total %v, the chart says %v", rollup, from, to, got.GetTotal(), total)
			}
			return got
		}
		today, soFar := ask(utc(3, 18, 0, 0), utc(3, 19, 0, 0)), ask(utc(3, 18, 0, 0), now)
		if len(soFar.GetPoints()) != 16 || !soFar.HasUsualTotal() {
			t.Fatalf("30-minute rollup %v: %d bands and a usual total: %v", rollup, len(soFar.GetPoints()), soFar.HasUsualTotal())
		}
		today.SetTotal(soFar.GetTotal())
		if !proto.Equal(today, soFar) {
			t.Errorf("30-minute rollup %v: to midnight %v, to now %v", rollup, today, soFar)
		}
		for _, from := range []time.Time{now, utc(3, 18, 17, 0)} {
			if later := ask(from, utc(3, 19, 0, 0)); later.HasUsualTotal() || len(later.GetPoints()) != 0 {
				t.Errorf("30-minute rollup %v, from %s on: %v", rollup, from, later)
			}
		}
	}
}
