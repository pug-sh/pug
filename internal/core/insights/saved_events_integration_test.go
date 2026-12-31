package insights_test

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const signedUpKind = "@d5l0a1b2c3d4e5f6g7h8"

// signedUp is the saved event "Signed up" as the server fills it in: a view of /welcome, an account_created, or any page view
// of a pro. filters are what a chart adds to it.
func signedUp(filters ...*commonv1.PropertyFilter) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{
		Event: commonv1.EventFilter_builder{Kind: proto.String(signedUpKind), Filters: filters}.Build(),
		OneOf: []*commonv1.EventFilter{
			funnelStep("page_view", equals("$pathname", "/welcome")).GetEvent(),
			funnelStep("account_created").GetEvent(),
			funnelStep("page_view", equals("plan", "pro")).GetEvent(),
		},
	}.Build()
}

// measured has ev count something else than its events.
func measured(ev *insightsv1.EventQuery, agg insightsv1.AggregationType, property string) *insightsv1.EventQuery {
	ev.SetAggregation(agg)
	if property != "" {
		ev.SetAggregationProperty(property)
	}
	if agg == insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE {
		ev.SetPercentile(50)
	}
	return ev
}

// charted asks for events by day from 2 to 16 March 2026, and writes each series as its event, its breakdown and what its
// points add up to, or the number over the whole range where they don't, then each usual range. By weekday and hour it writes the
// hours that have any.
func charted(t *testing.T, e *insights.Executor, project string, spec *insightsv1.InsightQuerySpec) string {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, project, insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build(), utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if resp.HasSegmentation() {
		return fmt.Sprint(resp.GetSegmentation().GetTotal())
	}
	var lines []string
	for _, h := range resp.GetWeekdayHour().GetHours() {
		if h.GetValue() != 0 {
			lines = append(lines, fmt.Sprintf("day %d at %d: %v", h.GetWeekday(), h.GetHour(), h.GetValue()))
		}
	}
	for _, s := range resp.GetTrends().GetSeries() {
		total := s.GetTotal()
		if !s.HasTotal() {
			for _, p := range s.GetPoints() {
				total += p.GetValue()
			}
		}
		name := []string{strconv.Itoa(int(s.GetEventIndex())), s.GetEventKind()}
		for _, property := range slices.Sorted(maps.Keys(s.GetBreakdown())) {
			name = append(name, property+"="+s.GetBreakdown()[property])
		}
		lines = append(lines, fmt.Sprintf("%s: %v", strings.Join(name, " "), total))
	}
	slices.Sort(lines)
	for _, row := range resp.GetTrends().GetNestedTotals() {
		lines = append(lines, nestedRow(row.GetBreakdownValues(), row.GetTotal()))
	}
	for _, p := range resp.GetTrends().GetUsualRange().GetPoints() {
		if usual := fmt.Sprintf("usually %v to %v", p.GetLow(), p.GetHigh()); !slices.Contains(lines, usual) {
			lines = append(lines, usual)
		}
	}
	return strings.ReplaceAll(strings.Join(lines, ", "), signedUpKind, "Signed up")
}

func TestIntegration_ChartOfASavedEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))

	at := utc(3, 4, 10, 0)
	insertActions(t, ch.Conn, "acme",
		action{kind: "page_view", user: "ann", at: at, amount: 1.0, props: []string{"$pathname", "/welcome", "plan", "pro", "size", "s"}}, // fits twice
		action{kind: "page_view", user: "bob", at: at, amount: 2.0, props: []string{"$pathname", "/welcome", "size", "s"}},
		action{kind: "account_created", user: "bob", at: at, amount: 9.0, props: []string{"size", "l"}},
		action{kind: "account_created", user: "dan", at: at.AddDate(0, 0, 1), props: []string{"plan", "free"}},
		action{kind: "page_view", user: cookieless.IDPrefix + "x", at: at, props: []string{"$pathname", "/welcome"}},
		action{kind: "page_view", user: "cat", at: at, amount: 50.0, props: []string{"$pathname", "/pricing", "plan", "free"}},
		action{kind: "purchase", user: "cat", at: at, amount: 70.0, props: []string{"plan", "pro"}},
	)

	trends := func(events ...*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: events}.Build()
	}
	split := func(spec *insightsv1.InsightQuerySpec, properties ...string) *insightsv1.InsightQuerySpec {
		spec.SetBreakdowns(splitBy(properties...))
		return spec
	}
	nested := func(spec *insightsv1.InsightQuerySpec) *insightsv1.InsightQuerySpec {
		spec.SetNestBreakdowns(true)
		return spec
	}
	single := func(events ...*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(), Events: events}.Build()
	}
	byHour := func(event *insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR.Enum(), Events: []*insightsv1.EventQuery{event},
		}.Build()
	}
	const (
		users   = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
		perUser = insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
		sum     = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		largest = insightsv1.AggregationType_AGGREGATION_TYPE_MAX
		median  = insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE
	)
	everyKind := insightsv1.EventQuery_builder{Event: &commonv1.EventFilter{}}.Build()
	allKinds := insightsv1.EventQuery_builder{Event: &commonv1.EventFilter{}, CombineKinds: proto.Bool(true)}.Build()

	for _, tc := range []struct {
		name string
		spec *insightsv1.InsightQuerySpec
		want string
	}{
		{"an event that fits twice counts once", trends(signedUp(equals("plan", "pro"))), "0 Signed up: 1"},
		{"in total", trends(signedUp()), "0 Signed up: 5"},
		{"unique users", trends(measured(signedUp(), users, "")), "0 Signed up: 3"},
		{"per user", trends(measured(signedUp(equals("size", "s")), perUser, "")), "0 Signed up: 1"},
		{"a sum", trends(measured(signedUp(), sum, "amount")), "0 Signed up: 12"},
		{"the largest", trends(measured(signedUp(), largest, "amount")), "0 Signed up: 9"},
		{"a median", trends(measured(signedUp(), median, "amount")), "0 Signed up: 2"},
		{"by a property", split(trends(signedUp()), "plan"), "0 Signed up plan=: 3, 0 Signed up plan=free: 1, 0 Signed up plan=pro: 1"},
		{"each part of a part", nested(split(trends(signedUp(equals("size", "s"))), "size", "plan")), "all: 2, s: 2, s > : 1, s > pro: 1"},
		{"beside another event", trends(funnelStep("page_view"), signedUp()), "0 page_view: 4, 1 Signed up: 5"},
		{"beside itself", trends(signedUp(), measured(signedUp(), users, ""), signedUp(equals("size", "l"))), "0 Signed up: 5, 1 Signed up: 3, 2 Signed up: 1"},
		{"beside a median", trends(signedUp(), measured(funnelStep("purchase"), median, "amount")), "0 Signed up: 5, 1 purchase: 70"},
		{"beside each kind", trends(everyKind, signedUp()), "0 account_created: 2, 0 page_view: 4, 0 purchase: 1, 1 Signed up: 5"},
		{"beside all kinds", trends(allKinds, signedUp(), everyKind), "0 : 7, 1 Signed up: 5, 2 account_created: 2, 2 page_view: 4, 2 purchase: 1"},
		{"one number", single(signedUp()), "5"},
		{"one number, of users", single(measured(signedUp(), users, "")), "3"},
		{"one number, a median", single(measured(signedUp(), median, "amount")), "2"},
		{"one number, with another event", single(signedUp(), funnelStep("purchase")), "6"},
		{"one number, with every event", single(signedUp(), everyKind), "7"},
		// Two weeks have each of these hours twice.
		{"by weekday and hour", byHour(signedUp()), "day 3 at 10: 2, day 4 at 10: 0.5"},
		{"by weekday and hour, users", byHour(measured(signedUp(), users, "")), "day 3 at 10: 1, day 4 at 10: 0.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := charted(t, e, "acme", tc.spec); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	t.Run("with its usual range", func(t *testing.T) {
		// Two a day since February, by two of its events. The first one fits twice.
		var daily []action
		for day := utc(2, 1, 10, 0); day.Before(utc(3, 16, 0, 0)); day = day.AddDate(0, 0, 1) {
			daily = append(daily,
				action{kind: "page_view", user: "ann", at: day, props: []string{"$pathname", "/welcome", "plan", "pro"}},
				action{kind: "account_created", user: "bob", at: day})
		}
		insertActions(t, ch.Conn, "daily", daily...)
		spec := trends(signedUp())
		spec.SetIncludeUsualRange(true)
		if got, want := charted(t, e, "daily", spec), "0 Signed up: 28, usually 1 to 3"; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})
}

func TestIntegration_FunnelWithASavedEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	people := profiles.NewService(nil, ch.Conn).WithLimitedReader(e)

	at := utc(3, 4, 10, 0)
	saw := func(user, page string, after time.Duration, props ...string) action {
		return action{kind: "page_view", user: user, at: at.Add(after), props: append([]string{"$pathname", page, "visit", user}, props...)}
	}
	did := func(user, kind string, after time.Duration) action {
		return action{kind: kind, user: user, at: at.Add(after), props: []string{"visit", user}}
	}
	insertActions(t, ch.Conn, "acme",
		// One view, which is any page view and a sign-up, but stands for one step.
		saw("once", "/welcome", 0),
		saw("two pages", "/pricing", 0), saw("two pages", "/welcome", time.Minute),
		saw("by the event", "/pricing", 0), did("by the event", "account_created", 2*time.Minute), did("by the event", "purchase", 5*time.Minute),
		// Fits a sign-up twice, and is one.
		saw("a pro", "/welcome", 0, "plan", "pro"),
		did("only bought", "purchase", 0),
	)

	view, buy := funnelStep("page_view"), funnelStep("purchase")
	for _, tc := range []struct {
		name  string
		steps []*insightsv1.EventQuery
		want  string
	}{
		{"any page, then signed up", []*insightsv1.EventQuery{view, signedUp()}, "4, 2 [60 120]"},
		{"signed up, then bought", []*insightsv1.EventQuery{signedUp(), buy}, "4, 1 [180]"},
		{"signed up twice", []*insightsv1.EventQuery{signedUp(), signedUp()}, "4, 0 []"},
		{"only pros", []*insightsv1.EventQuery{view, signedUp(equals("plan", "pro"))}, "4, 0 []"},
		{"three steps", []*insightsv1.EventQuery{view, signedUp(), buy}, "4, 2 [60 120], 1 [180]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := funnelReq(0, tc.steps...)
			timed := askFunnel(t, e, "acme", req)
			if got := funnelText(timed); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
			// The one that only counts is another statement.
			req.GetSpec().SetIncludeStepTiming(false)
			steps, sameSteps := askFunnel(t, e, "acme", req).GetSeries()[0].GetSteps(), timed.GetSeries()[0].GetSteps()
			if len(steps) != len(tc.steps) || len(sameSteps) != len(tc.steps) {
				t.Fatalf("got %d steps without times and %d with them, want %d", len(steps), len(sameSteps), len(tc.steps))
			}
			for i, step := range steps {
				same := sameSteps[i]
				if step.GetTotal() != same.GetTotal() || step.GetEventKind() != same.GetEventKind() {
					t.Errorf("step %d is %v of %q without times, %v of %q with them", i, step.GetTotal(), step.GetEventKind(), same.GetTotal(), same.GetEventKind())
				}
				if want := tc.steps[i].GetEvent().GetKind(); step.GetEventKind() != want {
					t.Errorf("step %d is of %q, want %q", i, step.GetEventKind(), want)
				}
				list, err := e.FunnelPeople("acme", req, insights.FunnelAt{Min: i + 1}, utc(3, 20, 0, 0))
				if err != nil {
					t.Fatal(err)
				}
				if counts, err := people.CountInsight(t.Context(), "acme", list, false); err != nil || float64(counts.People) != step.GetTotal() {
					t.Errorf("step %d lists %d people (%v), want the chart's %v", i, counts.People, err, step.GetTotal())
				}
			}
			// Over time, the one day that has any people is the whole funnel.
			day := fmt.Sprintf("Mar 4 %v of %v", steps[len(steps)-1].GetTotal(), steps[0].GetTotal())
			if got := pointsText(askFunnel(t, e, "acme", overTime(proto.CloneOf(req))), "Jan 2", time.UTC); got != day {
				t.Errorf("over time: got %s, want %s", got, day)
			}
			// Everybody has one visit, so a funnel that counts visits says the same.
			req.GetSpec().SetIncludeStepTiming(true)
			req.GetSpec().SetSameProperties([]string{"visit"})
			if got := funnelText(askFunnel(t, e, "acme", req)); got != tc.want {
				t.Errorf("by visit: got %s, want %s", got, tc.want)
			}
			if got := pointsText(askFunnel(t, e, "acme", overTime(proto.CloneOf(req))), "Jan 2", time.UTC); got != day {
				t.Errorf("over time by visit: got %s, want %s", got, day)
			}
		})
	}
}
