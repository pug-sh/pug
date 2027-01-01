package insights_test

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/tzx"
)

// overTime has req say by day how many of those who started then finished.
func overTime(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	req.GetSpec().SetIncludePoints(true)
	req.SetGranularity(insightsv1.Granularity_GRANULARITY_DAY)
	return req
}

// pointsText writes each series' points as when the bucket starts, how many finished and how many started, with a + on
// those that can still rise.
func pointsText(result *insightsv1.FunnelResult, layout string, loc *time.Location) string {
	var lines []string
	for _, series := range result.GetSeries() {
		var points []string
		for _, p := range series.GetPoints() {
			text := fmt.Sprintf("%s %d of %d", p.GetTime().AsTime().In(loc).Format(layout), p.GetConvertedCount(), p.GetStartedCount())
			if p.GetStillCounting() {
				text += "+"
			}
			points = append(points, text)
		}
		line := strings.Join(points, ", ")
		for _, property := range slices.Sorted(maps.Keys(series.GetBreakdown())) {
			line = series.GetBreakdown()[property] + ": " + line
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "; ")
}

// stepsText writes how many people each step has, in each series.
func stepsText(result *insightsv1.FunnelResult) string {
	var lines []string
	for _, series := range result.GetSeries() {
		var steps []string
		for _, step := range series.GetSteps() {
			steps = append(steps, fmt.Sprint(step.GetTotal()))
		}
		line := strings.Join(steps, ", ")
		for _, property := range slices.Sorted(maps.Keys(series.GetBreakdown())) {
			line = series.GetBreakdown()[property] + ": " + line
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "; ")
}

func TestIntegration_FunnelPoints(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	did := func(kind, user string, at time.Time) action { return action{kind: kind, user: user, at: at} }
	open, buy, add := funnelStep("app_open"), funnelStep("purchase"), funnelStep("add_to_cart")
	const day, second = 24 * time.Hour, time.Second
	for i, tc := range []struct {
		name   string
		limit  time.Duration
		steps  []*insightsv1.EventQuery
		events []action
		steps0 string // what the steps say
		want   string
	}{
		{"it counts for the day somebody started", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 4, 10, 0)), did("purchase", "ann", utc(3, 7, 9, 0)), did("app_open", "bob", utc(3, 4, 11, 0)),
		}, "2, 1", "Mar 4 1 of 2"},
		{"who starts on two days counts on both", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 3, 10, 0)), did("app_open", "ann", utc(3, 5, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)),
		}, "1, 1", "Mar 3 1 of 1, Mar 5 1 of 1"},
		{"the limit runs from each start", 2 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 3, 10, 0)), did("app_open", "ann", utc(3, 5, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)),
		}, "1, 1", "Mar 3 0 of 1, Mar 5 1 of 1"},
		{"twice on one day is one, and any start of it will do", 2 * time.Hour, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 4, 8, 0)), did("app_open", "ann", utc(3, 4, 12, 0)), did("purchase", "ann", utc(3, 4, 13, 0)),
			did("app_open", "bob", utc(3, 4, 8, 0)), did("app_open", "bob", utc(3, 4, 12, 0)), did("purchase", "bob", utc(3, 4, 9, 0)),
		}, "2, 2", "Mar 4 2 of 2"},
		{"bought after the dates", 3 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 20, 0)), did("purchase", "ann", utc(3, 17, 20, 0)),
		}, "1, 1", "Mar 15 1 of 1"},
		{"started after the dates", 3 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 20, 0)), did("app_open", "ann", utc(3, 16, 0, 0)), did("app_open", "bob", utc(3, 16, 1, 0)),
			did("purchase", "ann", utc(3, 18, 21, 0)), did("purchase", "bob", utc(3, 16, 2, 0)),
		}, "1, 0", "Mar 15 0 of 1"},
		{"to the second", 2 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 4, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)),
			did("app_open", "bob", utc(3, 5, 10, 0)), did("purchase", "bob", utc(3, 7, 10, 0).Add(second)),
		}, "2, 1", "Mar 4 1 of 1, Mar 5 0 of 1"},
		{"every step, in order", 7 * day, []*insightsv1.EventQuery{open, add, buy}, []action{
			did("app_open", "ann", utc(3, 4, 10, 0)), did("add_to_cart", "ann", utc(3, 5, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)),
			did("app_open", "bob", utc(3, 4, 10, 0)), did("purchase", "bob", utc(3, 5, 10, 0)), did("add_to_cart", "bob", utc(3, 6, 10, 0)),
			did("app_open", "cat", utc(3, 4, 10, 0)), did("purchase", "cat", utc(3, 5, 10, 0)),
		}, "3, 2, 1", "Mar 4 1 of 3"},
		{"one step alone", 7 * day, []*insightsv1.EventQuery{buy}, []action{
			did("purchase", "ann", utc(3, 4, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)), did("purchase", "bob", utc(3, 6, 10, 0)),
		}, "2", "Mar 4 1 of 1, Mar 6 2 of 2"},
		{"a purchase isn't the next one too", 7 * day, []*insightsv1.EventQuery{buy, buy}, []action{
			did("purchase", "ann", utc(3, 4, 10, 0)), did("purchase", "ann", utc(3, 6, 10, 0)), did("purchase", "bob", utc(3, 6, 10, 0)),
		}, "2, 1", "Mar 4 1 of 1, Mar 6 0 of 2"},
		{"the next one can come after the dates", 7 * day, []*insightsv1.EventQuery{buy, buy}, []action{
			did("purchase", "ann", utc(3, 15, 10, 0)), did("purchase", "ann", utc(3, 16, 10, 0)), did("purchase", "ann", utc(3, 17, 10, 0)),
		}, "1, 1", "Mar 15 1 of 1+"},
		{"dated after now", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 14, 10, 0)), did("purchase", "ann", utc(3, 20, 0, 1)),
			did("app_open", "bob", utc(3, 14, 10, 0)), did("purchase", "bob", utc(3, 19, 23, 59)),
		}, "2, 1", "Mar 14 1 of 2+"},
		{"nobody started", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{did("purchase", "ann", utc(3, 4, 10, 0))}, "0, 0", ""},
		{"nobody did anything", 7 * day, []*insightsv1.EventQuery{open, buy}, nil, "", ""},
		{"visitors without consent and bots", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 4, 10, 0)), did("app_open", "cookieless-1", utc(3, 4, 10, 0)),
			{kind: "app_open", user: "bot", at: utc(3, 4, 10, 0), props: []string{"$bot", ""}},
		}, "1, 0", "Mar 4 0 of 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			req := overTime(funnelReq(tc.limit, tc.steps...))
			result := askFunnel(t, e, project, req)
			if got := stepsText(result); got != tc.steps0 {
				t.Errorf("the steps are %q, want %q", got, tc.steps0)
			}
			if got := pointsText(result, "Jan 2", time.UTC); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
			if got := result.GetConversionWindow().AsDuration(); got != tc.limit {
				t.Errorf("the answer allowed %s, want %s", got, tc.limit)
			}

			// The steps, and how long they took, are those of the funnel without points.
			req.GetSpec().SetIncludePoints(false)
			without := askFunnel(t, e, project, req)
			if got, want := funnelText(result), funnelText(without); got != want {
				t.Errorf("the steps are %q with points and %q without", got, want)
			}
			if without.HasConversionWindow() || pointsText(without, "Jan 2", time.UTC) != strings.Repeat("; ", max(0, len(without.GetSeries())-1)) {
				t.Errorf("points nobody asked for: %v", without)
			}
		})
	}
}

// Without a limit, the answer goes by one that fits the dates, its steps too, and says which.
func TestIntegration_FunnelPointsPickALimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	var events []action
	for user, days := range map[string]int{"ann": 6, "bob": 8} {
		events = append(events, action{kind: "app_open", user: user, at: utc(3, 3, 10, 0)}, action{kind: "purchase", user: user, at: utc(3, 3+days, 10, 0)})
	}
	insertActions(t, ch.Conn, "acme", events...)
	result := askFunnel(t, insights.NewExecutor(ch.Conn), "acme", overTime(funnelReq(0, funnelStep("app_open"), funnelStep("purchase"))))
	if got, want := stepsText(result)+"; "+pointsText(result, "Jan 2", time.UTC), "2, 1; Mar 3 1 of 2"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got, want := result.GetConversionWindow().AsDuration(), 7*24*time.Hour; got != want {
		t.Errorf("the answer allowed %s, want %s", got, want)
	}
}

// A bucket is final once the limit is over for whoever started in its last second, or seven years after the dates, since
// no later event counts.
func TestIntegration_FunnelPointsStillCounting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	var events []action
	for day := 2; day < 9; day++ {
		events = append(events, action{kind: "app_open", user: "ann", at: utc(3, day, 10, 0)})
	}
	insertActions(t, ch.Conn, "acme", events...)
	const twoDays, year = 2 * 24 * time.Hour, 365 * 24 * time.Hour
	for _, tc := range []struct {
		name  string
		limit time.Duration
		to    time.Time
		now   time.Time
		want  string // the first day that can still rise, "" for none
	}{
		{"a second before March 4's two days are over", twoDays, utc(3, 8, 0, 0), utc(3, 7, 0, 0).Add(-time.Second), "Mar 4"},
		{"once they are over", twoDays, utc(3, 8, 0, 0), utc(3, 7, 0, 0), "Mar 5"},
		{"until now, in the middle of a day", twoDays, utc(3, 7, 12, 0), utc(3, 7, 12, 0), "Mar 5"},
		{"the last day ends with the dates", twoDays, utc(3, 7, 12, 0), utc(3, 9, 12, 0), ""},
		{"a second earlier", twoDays, utc(3, 7, 12, 0), utc(3, 9, 12, 0).Add(-time.Second), "Mar 7"},
		{"eight years, a second before seven are over", 8 * year, utc(3, 8, 0, 0), utc(3, 8, 0, 0).Add(7*year - time.Second), "Mar 2"},
		{"eight years, once seven are over", 8 * year, utc(3, 8, 0, 0), utc(3, 8, 0, 0).Add(7 * year), ""},
	} {
		req := overTime(funnelReq(tc.limit, funnelStep("app_open"), funnelStep("purchase")))
		req.SetTimeRange(statsRange(utc(3, 2, 0, 0), tc.to))
		resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, p := range resp.GetFunnel().GetSeries()[0].GetPoints() {
			switch at := p.GetTime().AsTime().Format("Jan 2"); {
			case p.GetStillCounting() && got == "":
				got = at
			case !p.GetStillCounting() && got != "":
				t.Errorf("%s: %s is final and %s isn't", tc.name, at, got)
			}
		}
		if got != tc.want {
			t.Errorf("%s: the first day that can still rise is %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A bucket is one of the chart's, in the project's time zone, on the days the clocks change too.
func TestIntegration_FunnelPointsBuckets(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	const (
		hour  = insightsv1.Granularity_GRANULARITY_HOUR
		day   = insightsv1.Granularity_GRANULARITY_DAY
		week  = insightsv1.Granularity_GRANULARITY_WEEK
		month = insightsv1.Granularity_GRANULARITY_MONTH
	)
	for i, tc := range []struct {
		name, zone  string
		granularity insightsv1.Granularity
		from, to    string // in the zone
		starts      []string
		now         string
		want        string
	}{
		{"by the hour, half an hour off", "Asia/Kolkata", hour, "2026-03-04 00:00", "2026-03-05 00:00",
			[]string{"2026-03-04 00:10", "2026-03-04 00:59", "2026-03-04 01:00"}, "2026-03-04 02:59",
			"Mar 4 00:00 1 of 1, Mar 4 01:00 1 of 1+"},
		{"midnight there", "Asia/Kolkata", day, "2026-03-02 00:00", "2026-03-06 00:00",
			[]string{"2026-03-03 23:59", "2026-03-04 00:00"}, "2026-03-10 00:00",
			"Mar 3 00:00 1 of 1, Mar 4 00:00 1 of 1"},
		{"weeks start on Monday", "Asia/Kolkata", week, "2026-03-04 00:00", "2026-03-18 00:00",
			[]string{"2026-03-04 10:00", "2026-03-08 23:59", "2026-03-09 00:00"}, "2026-03-20 00:00",
			"Mar 2 00:00 1 of 1, Mar 9 00:00 1 of 1"},
		{"by month", "Asia/Kolkata", month, "2026-01-31 00:00", "2026-03-02 00:00",
			[]string{"2026-01-31 10:00", "2026-02-01 00:00", "2026-03-01 00:30"}, "2026-03-02 00:00",
			"Jan 1 00:00 1 of 1, Feb 1 00:00 1 of 1, Mar 1 00:00 1 of 1+"},
		{"a day of 23 hours", "America/New_York", day, "2026-03-07 00:00", "2026-03-10 00:00",
			[]string{"2026-03-08 23:30", "2026-03-09 00:30"}, "2026-03-09 02:00",
			"Mar 8 00:00 1 of 1, Mar 9 00:00 1 of 1+"},
		{"a day of 25 hours", "America/New_York", day, "2026-10-31 00:00", "2026-11-03 00:00",
			[]string{"2026-11-01 23:30", "2026-11-02 00:30"}, "2026-11-02 01:00",
			"Nov 1 00:00 1 of 1, Nov 2 00:00 1 of 1+"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := tzx.Load(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			at := func(s string) time.Time {
				when, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
				if err != nil {
					t.Fatal(err)
				}
				return when
			}
			project := fmt.Sprintf("project-%d", i)
			for _, start := range tc.starts {
				insertActions(t, ch.Conn, project, action{kind: "app_open", user: "ann", at: at(start)}, action{kind: "purchase", user: "ann", at: at(start).Add(time.Minute)})
			}
			req := overTime(funnelReq(time.Hour, funnelStep("app_open"), funnelStep("purchase")))
			req.SetTimeRange(statsRange(at(tc.from), at(tc.to)))
			req.SetGranularity(tc.granularity)
			req.SetTimezone(tc.zone)
			resp, err := insights.ExecuteQuery(t.Context(), e, project, req, at(tc.now))
			if err != nil {
				t.Fatal(err)
			}
			if got := pointsText(resp.GetFunnel(), "Jan 2 15:04", loc); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// In each bucket somebody is under the value of their first start in it, so a value can have points without a step. It
// comes after those with steps, and beyond the limit all values are one.
func TestIntegration_FunnelPointsInABreakdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	open := func(user, via string, at time.Time) action {
		return action{kind: "app_open", user: user, at: at, props: []string{"via", via}}
	}
	bought := func(user string, at time.Time) action { return action{kind: "purchase", user: user, at: at} }
	insertActions(t, ch.Conn, "acme",
		open("ann", "ad", utc(3, 3, 10, 0)), open("ann", "newsletter", utc(3, 5, 10, 0)), bought("ann", utc(3, 5, 11, 0)),
		open("bob", "ad", utc(3, 3, 10, 0)), open("bob", "newsletter", utc(3, 5, 10, 0)), open("bob", "app", utc(3, 5, 9, 0)),
		open("cat", "ad", utc(3, 3, 10, 0)), open("cat", "newsletter", utc(3, 5, 10, 0)),
		open("dan", "search", utc(3, 3, 10, 0)), bought("dan", utc(3, 4, 10, 0)),
	)
	for _, tc := range []struct {
		limit         int32
		steps, points string
	}{
		{0, "ad: 3, 1; app: 0, 0; newsletter: 0, 0; search: 1, 1", "ad: Mar 3 1 of 3; app: Mar 5 0 of 1; newsletter: Mar 5 1 of 2; search: Mar 3 1 of 1"},
		{3, "$others: 0, 0; ad: 3, 1; newsletter: 0, 0; search: 1, 1", "$others: Mar 5 0 of 1; ad: Mar 3 1 of 3; newsletter: Mar 5 1 of 2; search: Mar 3 1 of 1"},
		{2, "$others: 0, 0; ad: 3, 1; search: 1, 1", "$others: Mar 5 1 of 3; ad: Mar 3 1 of 3; search: Mar 3 1 of 1"},
		{1, "$others: 1, 1; ad: 3, 1", "$others: Mar 3 1 of 1, Mar 5 1 of 3; ad: Mar 3 1 of 3"},
	} {
		req := splitFunnel(overTime(funnelReq(7*24*time.Hour, funnelStep("app_open"), funnelStep("purchase"))), tc.limit, "via")
		result := askFunnel(t, e, "acme", req)
		if got := stepsText(result); got != tc.steps {
			t.Errorf("with %d values, the steps are\n     %s\nwant %s", tc.limit, got, tc.steps)
		}
		if got := pointsText(result, "Jan 2", time.UTC); got != tc.points {
			t.Errorf("with %d values, the points are\n     %s\nwant %s", tc.limit, got, tc.points)
		}
	}
}

// Of two starts at one moment the one with the smaller values counts, as in the steps, whatever the events' ids.
func TestIntegration_FunnelPointsOfTwoStartsAtOneMoment(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	var events []action
	for i := range 12 {
		view := action{kind: "page_view", user: fmt.Sprintf("person-%d", i), at: utc(3, 4, 10, 0)}
		for j, via := range []string{"post", "ad"} {
			view.props = []string{"via", via}
			events = append(events, view.withID(2*i+j+1))
		}
	}
	insertActions(t, ch.Conn, "acme", events...)
	for next, want := range map[string]string{
		"purchase":  "ad: 12, 0 | ad: Mar 4 0 of 12",
		"page_view": "ad: 12, 12 | ad: Mar 4 12 of 12", // each event could stand for either step
	} {
		req := splitFunnel(overTime(funnelReq(24*time.Hour, funnelStep("page_view"), funnelStep(next))), 0, "via")
		result := askFunnel(t, e, "acme", req)
		if got := stepsText(result) + " | " + pointsText(result, "Jan 2", time.UTC); got != want {
			t.Errorf("page_view, then %s:\n     %s\nwant %s", next, got, want)
		}
	}
}

// With a later breakdown_step, a day has whoever started on it and then got to that step, under the values they had there.
func TestIntegration_FunnelPointsByALaterStep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	did := func(kind, user, pays string, at time.Time) action {
		return action{kind: kind, user: user, at: at, props: []string{"pays_by", pays}}
	}
	insertActions(t, ch.Conn, "acme",
		did("app_open", "ann", "", utc(3, 3, 10, 0)), did("checkout", "ann", "card", utc(3, 4, 10, 0)), did("purchase", "ann", "", utc(3, 5, 10, 0)),
		did("app_open", "bob", "", utc(3, 3, 10, 0)), did("checkout", "bob", "cash", utc(3, 3, 11, 0)),
		// The second time, by card. The purchase is in time for both.
		did("app_open", "cat", "", utc(3, 3, 10, 0)), did("checkout", "cat", "cash", utc(3, 3, 11, 0)),
		did("app_open", "cat", "", utc(3, 6, 10, 0)), did("checkout", "cat", "card", utc(3, 6, 11, 0)), did("purchase", "cat", "", utc(3, 6, 12, 0)),
		// There too late the first time, and in time the second.
		did("app_open", "dan", "", utc(3, 3, 10, 0)), did("checkout", "dan", "transfer", utc(3, 11, 10, 0)),
		did("app_open", "dan", "", utc(3, 12, 10, 0)), did("checkout", "dan", "card", utc(3, 12, 11, 0)),
		did("app_open", "eve", "", utc(3, 3, 10, 0)), did("purchase", "eve", "card", utc(3, 3, 11, 0)),
	)
	e := insights.NewExecutor(ch.Conn)
	for _, tc := range []struct {
		limit         int32
		steps, points string
	}{
		{0, "card: 1, 1, 1; cash: 2, 2, 1; transfer: 1, 1, 0; 1, 0, 0", "card: Mar 3 1 of 1, Mar 6 1 of 1, Mar 12 0 of 1; cash: Mar 3 1 of 2; transfer: ; "},
		{1, "$others: 2, 2, 1; cash: 2, 2, 1; 1, 0, 0", "$others: Mar 3 1 of 1, Mar 6 1 of 1, Mar 12 0 of 1; cash: Mar 3 1 of 2; "},
	} {
		req := splitFunnel(overTime(funnelReq(7*24*time.Hour, funnelStep("app_open"), funnelStep("checkout"), funnelStep("purchase"))), tc.limit, "pays_by")
		req.GetSpec().SetBreakdownStep(2)
		result := askFunnel(t, e, "acme", req)
		if got := stepsText(result); got != tc.steps {
			t.Errorf("with %d values, the steps are\n     %s\nwant %s", tc.limit, got, tc.steps)
		}
		if got := pointsText(result, "Jan 2", time.UTC); got != tc.points {
			t.Errorf("with %d values, the points are\n     %s\nwant %s", tc.limit, got, tc.points)
		}
	}
}

// By try, a day has the tries that began on it, and events of no try count nowhere.
func TestIntegration_FunnelPointsByTry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	did := func(kind, user, attempt, via string, at time.Time) action {
		return action{kind: kind, user: user, at: at, props: []string{"attempt_id", attempt, "via", via}}
	}
	insertActions(t, ch.Conn, "acme",
		did("checkout", "ann", "1", "ad", utc(3, 4, 10, 0)), did("checkout", "ann", "2", "ad", utc(3, 4, 11, 0)), did("purchase", "ann", "2", "", utc(3, 5, 10, 0)),
		did("checkout", "ann", "3", "app", utc(3, 5, 11, 0)), did("purchase", "ann", "3", "", utc(3, 5, 12, 0)),
		did("checkout", "bob", "1", "app", utc(3, 5, 10, 0)), did("checkout", "bob", "1", "ad", utc(3, 6, 10, 0)), did("purchase", "bob", "1", "", utc(3, 6, 11, 0)),
		did("checkout", "cat", "", "ad", utc(3, 5, 10, 0)), did("purchase", "cat", "", "ad", utc(3, 5, 11, 0)),
	)
	e := insights.NewExecutor(ch.Conn)
	req := byTry(overTime(funnelReq(7*24*time.Hour, funnelStep("checkout"), funnelStep("purchase"))), "attempt_id")
	for _, split := range []bool{false, true} {
		steps, points := "4, 3", "Mar 4 1 of 2, Mar 5 2 of 2, Mar 6 1 of 1"
		if split {
			splitFunnel(req, 0, "via")
			steps, points = "ad: 2, 1; app: 2, 2", "ad: Mar 4 1 of 2, Mar 6 1 of 1; app: Mar 5 2 of 2"
		}
		result := askFunnel(t, e, "acme", req)
		if got := stepsText(result); got != steps {
			t.Errorf("split %v, the steps are %s, want %s", split, got, steps)
		}
		if got := pointsText(result, "Jan 2", time.UTC); got != points {
			t.Errorf("split %v, the points are %s, want %s", split, got, points)
		}
		if got, want := stepEvents(result), "6 without 1, 4 without 1"; got != want {
			t.Errorf("split %v, the steps have %s events, want %s", split, got, want)
		}
	}
}

// Random events in random funnels, by person and by try, whole and split, with and without steps that can share an event,
// by the values of any step but the last, against a search that tries every start. The steps are those of the funnel
// without points, and a bucket's numbers those of the funnel over its dates alone.
func TestIntegration_FunnelPointsAgreeWithTryingEveryStart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	random, later := rand.New(rand.NewPCG(5, 6)), rand.New(rand.NewPCG(7, 8))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	var events []action
	for i := range 200 {
		person := fmt.Sprintf("person-%d", i)
		ids := []string{person}
		if i%5 == 0 {
			ids = append(ids, "visitor-"+person)
			knowAs(t, ch, "acme", person, ids[1])
		}
		for _, n := range random.Perm(500)[:1+random.IntN(25)] { // from March 1 to 21, no two in the same hour
			did := action{
				kind: pick("page_view", "page_view", "click"), user: pick(ids...), at: utc(3, 1, 0, 0).Add(time.Duration(n)*time.Hour + time.Duration(random.IntN(3600))*time.Second),
				props: []string{"page", pick("home", "pricing", "docs"), "attempt_id", pick("", "1", "2"), "via", pick("", "ad", "ad", "email", "post", "app"), "plan", pick("free", "pro")},
			}
			events = append(events, did.withID(len(events)+1))
			if later.IntN(8) == 0 { // but some twice in one moment, under other values
				did.props = append(slices.Clone(did.props[:4]), "via", []string{"", "ad", "email", "post"}[later.IntN(4)], "plan", "pro")
				events = append(events, did.withID(len(events)+1))
			}
		}
	}
	insertActions(t, ch.Conn, "acme", events...)
	prop := func(a action, name string) string { return a.props[slices.Index(a.props, name)+1] }
	slices.SortStableFunc(events, func(a, b action) int { // of two in one moment, the one with the smaller values counts
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(prop(a, "via"), prop(b, "via")), cmp.Compare(prop(a, "plan"), prop(b, "plan")))
	})
	// Unless a later step splits the funnel: all of these have steps that can share an event then, and which of the two
	// came first goes by a number of their ids (placesExpr). Two with the same number count as one event.
	var places map[string]uint8
	if err := ch.Conn.QueryRow(t.Context(), "SELECT mapFromArrays(groupArray(toString(event_id)), groupArray(toUInt8(cityHash64(event_id) % 256))) FROM events").Scan(&places); err != nil {
		t.Fatal(err)
	}

	type step struct {
		query *insightsv1.EventQuery
		fits  func(action) bool
	}
	steps := []step{
		{funnelStep("page_view"), func(a action) bool { return a.kind == "page_view" }},
		{funnelStep("click"), func(a action) bool { return a.kind == "click" }},
		{funnelStep("page_view", equals("page", "pricing")), func(a action) bool { return a.kind == "page_view" && prop(a, "page") == "pricing" }},
		{funnelStep("", equals("page", "home")), func(a action) bool { return prop(a, "page") == "home" }},
	}
	next := func(own []action, i int, s step) int { // the index of the next event after i that fits s, or -1
		for j := i + 1; j < len(own); j++ {
			if s.fits(own[j]) && (own[j].at.After(own[i].at) || places[own[j].id] != places[own[i].id]) {
				return j
			}
		}
		return -1
	}
	now, zones := utc(3, 20, 0, 0), []string{"", "Asia/Kolkata", "America/New_York"}
	granularities := []insightsv1.Granularity{
		insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY,
		insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH,
	}
	for round := range 120 {
		limit := time.Duration(1+random.IntN(200)) * time.Hour
		picked := make([]step, 1+random.IntN(4))
		queries := make([]*insightsv1.EventQuery, len(picked))
		for i := range picked {
			picked[i] = steps[random.IntN(len(steps))]
			queries[i] = picked[i].query
		}
		req := overTime(funnelReq(limit, queries...))
		zone, tries := zones[random.IntN(len(zones))], round%2 == 1
		loc, err := tzx.Load(zone)
		if err != nil {
			t.Fatal(err)
		}
		req.SetTimezone(zone)
		req.SetGranularity(granularities[random.IntN(len(granularities))])
		req.GetSpec().SetIncludeStepTiming(round%4 < 2)
		if tries {
			byTry(req, "attempt_id")
		}
		split := [][]string{nil, {"via"}, {"via", "plan"}}[round%3]
		shown := 1 + random.IntN(12)
		by := 1 // the step that the values come from
		if split != nil {
			splitFunnel(req, int32(shown), split...)
			if len(picked) > 1 {
				by += later.IntN(len(picked) - 1)
				req.GetSpec().SetBreakdownStep(int32(by))
			}
		}
		from, to := req.GetTimeRange().GetFrom().AsTime(), req.GetTimeRange().GetTo().AsTime()
		buckets := insights.ChartBuckets(req.GetGranularity(), from.In(loc), to)
		bucketOf := func(at time.Time) int { // the last one that starts by then
			i, found := slices.BinarySearchFunc(buckets, at, time.Time.Compare)
			if !found {
				i--
			}
			return i
		}

		// The events that belong together, until the limit of the last start is over.
		type unit struct{ person, attempt string }
		units := map[unit][]action{}
		for _, a := range events {
			u := unit{person: strings.TrimPrefix(a.user, "visitor-")}
			if tries {
				u.attempt = prop(a, "attempt_id")
			}
			if (u.attempt != "" || !tries) && !a.at.Before(from) && a.at.Before(now) {
				units[u] = append(units[u], a)
			}
		}
		type count struct{ started, converted int }
		type part struct {
			first   int // how many had their very first start under it
			started int
			points  map[int]count
		}
		parts := map[string]*part{}
		under := func(own []action, start int) *part { // the values are those of the event that got them to that step
			for _, s := range picked[1:by] {
				start = next(own, start, s)
			}
			var values []string
			for _, property := range split {
				values = append(values, prop(own[start], property))
			}
			name := strings.Join(values, "\x00")
			if parts[name] == nil {
				parts[name] = &part{points: map[int]count{}}
			}
			return parts[name]
		}
		for _, own := range units {
			if by > 1 {
				slices.SortStableFunc(own, func(a, b action) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(places[a.id], places[b.id])) })
			}
			type starts struct{ first, reached int } // the first of them, and the furthest step of any
			var all starts
			in := map[int]*starts{}
			for i, start := range own {
				if !picked[0].fits(start) || !start.at.Before(to) {
					continue
				}
				reached, last := 1, i
				for reached < len(picked) {
					if last = next(own, last, picked[reached]); last < 0 || own[last].at.Sub(start.at) > limit {
						break
					}
					reached++
				}
				bucket := bucketOf(start.at)
				if in[bucket] == nil {
					in[bucket] = &starts{first: i}
				}
				if all.reached == 0 {
					all.first = i
				}
				in[bucket].reached, all.reached = max(in[bucket].reached, reached), max(all.reached, reached)
			}
			if all.reached >= by {
				under(own, all.first).first++
			}
			for bucket, s := range in {
				if s.reached < by {
					continue
				}
				p := under(own, s.first)
				c := count{p.points[bucket].started + 1, p.points[bucket].converted}
				if s.reached == len(picked) {
					c.converted++
				}
				p.points[bucket] = c
				p.started++
			}
		}
		largest := slices.SortedFunc(maps.Keys(parts), func(a, b string) int {
			p, q := parts[a], parts[b]
			byStarts := 0
			if p.first == 0 && q.first == 0 {
				byStarts = cmp.Compare(q.started, p.started)
			}
			return cmp.Or(cmp.Compare(q.first, p.first), byStarts, cmp.Compare(a, b))
		})
		want := map[string]map[int]count{}
		for i, name := range largest {
			points := parts[name].points
			if split != nil && i >= shown {
				name = strings.Join(slices.Repeat([]string{"$others"}, len(split)), "\x00")
			}
			if want[name] == nil {
				want[name] = map[int]count{}
			}
			for bucket, c := range points {
				sum := want[name][bucket]
				want[name][bucket] = count{sum.started + c.started, sum.converted + c.converted}
			}
		}

		resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, now)
		if err != nil {
			t.Fatal(err)
		}
		result, got := resp.GetFunnel(), map[string]map[int]count{}
		nameOf := func(series *insightsv1.FunnelSeries) string {
			var values []string
			for _, property := range split {
				values = append(values, series.GetBreakdown()[property])
			}
			return strings.Join(values, "\x00")
		}
		for i, series := range result.GetSeries() {
			if series.GetBeforeBreakdownStep() {
				if len(series.GetPoints()) > 0 || i < len(result.GetSeries())-1 {
					t.Errorf("%d: those who never got to step %d are series %d, with the points %v", round, by, i, series.GetPoints())
				}
				continue
			}
			name, last := nameOf(series), -1
			if got[name] != nil {
				t.Errorf("%d: two series for %q", round, name)
			}
			got[name] = map[int]count{}
			for _, p := range series.GetPoints() {
				bucket, found := slices.BinarySearchFunc(buckets, p.GetTime().AsTime(), time.Time.Compare)
				if !found || bucket <= last {
					t.Fatalf("%d: a point at %s, after bucket %d of %v", round, p.GetTime().AsTime().In(loc), last, buckets)
				}
				last = bucket
				got[name][bucket] = count{int(p.GetStartedCount()), int(p.GetConvertedCount())}
				end := to
				if bucket+1 < len(buckets) {
					end = buckets[bucket+1]
				}
				if want := end.Add(limit).After(now); p.GetStillCounting() != want {
					t.Errorf("%d: bucket %d can still rise: %v, want %v", round, bucket, p.GetStillCounting(), want)
				}
			}
		}
		about := fmt.Sprintf("%d: %v within %s, by try %v, the largest %d of %v at step %d, by %s in %q",
			round, queries, limit, tries, shown, split, by, req.GetGranularity(), zone)
		if !maps.EqualFunc(got, want, func(a, b map[int]count) bool { return maps.Equal(a, b) }) {
			t.Errorf("%s:\ngot  %v\nwant %v", about, got, want)
		}

		req.GetSpec().SetIncludePoints(false)
		if split == nil || len(parts) <= shown {
			alone, bucket := map[string]count{}, later.IntN(len(buckets))
			its := map[string]count{}
			for name, points := range got {
				if c, ok := points[bucket]; ok {
					its[name] = c
				}
			}
			start, end := buckets[bucket], to
			if start.Before(from) {
				start = from
			}
			if bucket+1 < len(buckets) {
				end = buckets[bucket+1]
			}
			only := proto.CloneOf(req)
			only.SetTimeRange(statsRange(start, end))
			resp, err := insights.ExecuteQuery(t.Context(), e, "acme", only, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, series := range resp.GetFunnel().GetSeries() {
				steps := series.GetSteps()
				if started := int(steps[0].GetTotal()); started > 0 && !series.GetBeforeBreakdownStep() {
					alone[nameOf(series)] = count{started, int(steps[len(steps)-1].GetTotal())}
				}
			}
			if !maps.Equal(its, alone) {
				t.Errorf("%s:\nbucket %d has %v\nand the funnel over its dates %v", about, bucket, its, alone)
			}
		}

		// Without the values that only later starts have, the steps are those of the funnel without points.
		without, err := insights.ExecuteQuery(t.Context(), e, "acme", req, now)
		if err != nil {
			t.Fatal(err)
		}
		result.SetSeries(slices.DeleteFunc(result.GetSeries(), func(s *insightsv1.FunnelSeries) bool {
			s.SetPoints(nil)
			return split != nil && s.GetSteps()[0].GetTotal() == 0
		}))
		result.ClearConversionWindow()
		if !proto.Equal(result, without.GetFunnel()) {
			t.Errorf("%s:\nwith points    %v\nwithout points %v", about, result, without.GetFunnel())
		}
	}
}

// Somebody who starts in every hour of two weeks and never finishes, beside the limits of a query.
func TestIntegration_FunnelPointsOfABusyPerson(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	var events []action
	for hour := range 14 * 24 {
		events = append(events, action{kind: "app_open", user: "ann", at: utc(3, 2, hour, 30)})
	}
	events = append(events, action{kind: "purchase", user: "ann", at: utc(3, 9, 0, 0)})
	insertActions(t, ch.Conn, "acme", events...)
	req := overTime(funnelReq(0, funnelStep("app_open"), funnelStep("purchase")))
	req.GetSpec().SetConversionWindow(durationpb.New(3 * time.Hour))
	req.SetGranularity(insightsv1.Granularity_GRANULARITY_HOUR)
	var points, converted int
	for _, p := range askFunnel(t, insights.NewExecutor(ch.Conn), "acme", req).GetSeries()[0].GetPoints() {
		points++
		converted += int(p.GetConvertedCount())
	}
	if points != 14*24 || converted != 3 { // from 21:30, 22:30 and 23:30
		t.Errorf("%d points with %d finished, want 336 with 3", points, converted)
	}
}
