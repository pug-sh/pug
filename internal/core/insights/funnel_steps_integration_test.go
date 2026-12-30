package insights_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// funnelStep is an event of kind, or of any kind with none, that passes the filters.
func funnelStep(kind string, filters ...*commonv1.PropertyFilter) *insightsv1.EventQuery {
	event := commonv1.EventFilter_builder{Filters: filters}.Build()
	if kind != "" {
		event.SetKind(kind)
	}
	return insightsv1.EventQuery_builder{Event: event}.Build()
}

// funnelReq asks how far people got from 2 to 16 March 2026, and how long each step took them. Without a
// window, they have the whole range for it.
func funnelReq(window time.Duration, steps ...*insightsv1.EventQuery) *insightsv1.QueryRequest {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: steps, IncludeStepTiming: proto.Bool(true),
	}.Build()
	if window > 0 {
		spec.SetConversionWindow(durationpb.New(window))
	}
	return insightsv1.QueryRequest_builder{Spec: spec, TimeRange: statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}.Build()
}

// funnel asks req, and writes each step as how many people reached it and the seconds it took each of them,
// so a step has as many times as people.
func funnel(t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest) string {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, project, req, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, series := range resp.GetFunnel().GetSeries() {
		var steps []string
		for i, step := range series.GetSteps() {
			text := fmt.Sprint(step.GetTotal())
			if i > 0 {
				text += fmt.Sprint(" ", step.GetTiming().GetSampleSeconds())
			}
			steps = append(steps, text)
		}
		line := strings.Join(steps, ", ")
		for _, value := range series.GetBreakdown() {
			line = value + ": " + line
		}
		lines = append(lines, line)
	}
	slices.Sort(lines)
	return strings.Join(lines, "; ")
}

func TestIntegration_FunnelTakesAnEventForOneStep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	at := utc(3, 4, 10, 0)
	// done is kind done by user at each of these times after ten o'clock.
	done := func(kind, user string, after ...time.Duration) []action {
		events := make([]action, len(after))
		for i, d := range after {
			events[i] = action{kind: kind, user: user, at: at.Add(d)}
		}
		return events
	}
	saw := func(page, user string, after ...time.Duration) []action {
		events := done("page_view", user, after...)
		for i := range events {
			events[i].props = []string{"page", page}
		}
		return events
	}
	const minute, hour = time.Minute, time.Hour
	buy, view, click, pricing := funnelStep("purchase"), funnelStep("page_view"), funnelStep("click"), funnelStep("page_view", equals("page", "pricing"))

	// Events of the same moment, with ids in every order. Two of twoAtOnce could share a place if their ids were random.
	var twoAtOnce, homeAndPricing, clickAndView []action
	for i := range 20 {
		user := fmt.Sprintf("user-%d", i)
		for j, event := range done("purchase", user, 0, 0) {
			event.id = fmt.Sprintf("00000000-0000-0000-0000-%012d", 2*i+j)
			twoAtOnce = append(twoAtOnce, event)
		}
		homeAndPricing = append(homeAndPricing, slices.Concat(saw("home", user, 0), saw("pricing", user, 0))...)
		clickAndView = append(clickAndView, slices.Concat(done("page_view", user, 0, minute), done("click", user, minute))...)
	}
	twenty := func(seconds string) string { return "[" + strings.TrimSpace(strings.Repeat(seconds+" ", 20)) + "]" }

	for i, tc := range []struct {
		name   string
		window time.Duration
		steps  []*insightsv1.EventQuery
		events []action
		want   string
	}{
		{"the same step twice", 0, []*insightsv1.EventQuery{buy, buy}, slices.Concat(
			done("purchase", "once", 0), done("purchase", "twice", 0, minute), done("purchase", "three times", 0, 2*minute, 5*minute),
		), "3, 2 [60 120]"},
		{"the same step three times", 0, []*insightsv1.EventQuery{buy, buy, buy}, slices.Concat(
			done("purchase", "once", 0), done("purchase", "twice", 0, minute), done("purchase", "three times", 0, 2*minute, 5*minute),
			done("purchase", "four times", 0, 3*minute, 7*minute, hour),
		), "4, 3 [60 120 180], 2 [180 240]"},
		{"any page, then one of them", 0, []*insightsv1.EventQuery{view, pricing}, slices.Concat(
			saw("pricing", "only pricing", 0),
			saw("home", "home first", 0), saw("pricing", "home first", minute),
			saw("pricing", "home later", 0), saw("home", "home later", minute),
			saw("pricing", "pricing twice", 0, 2*minute),
		), "4, 2 [60 120]"},
		{"one page, then any of them", 0, []*insightsv1.EventQuery{pricing, view}, slices.Concat(
			saw("pricing", "only pricing", 0),
			saw("home", "home first", 0), saw("pricing", "home first", minute),
			saw("pricing", "home later", 0), saw("home", "home later", minute),
		), "3, 1 [60]"},
		{"a step of any kind", 0, []*insightsv1.EventQuery{funnelStep("signup"), funnelStep("", equals("plan", "pro"))}, []action{
			{kind: "signup", user: "signed up", at: at, props: []string{"plan", "pro"}},
			{kind: "signup", user: "and paid", at: at, props: []string{"plan", "pro"}},
			{kind: "invoice", user: "and paid", at: at.Add(minute), props: []string{"plan", "pro"}},
		}, "2, 1 [60]"},
		{"there and back", 0, []*insightsv1.EventQuery{view, click, view}, slices.Concat(
			done("page_view", "left", 0), done("click", "left", 500*time.Millisecond),
			done("page_view", "came back", 0, 2*minute), done("click", "came back", minute),
			done("page_view", "never clicked", 0, minute),
		), "3, 2 [0.5 60], 1 [60]"},
		{"within one second", 0, []*insightsv1.EventQuery{buy, buy}, done("purchase", "ann", 100*time.Millisecond, 850*time.Millisecond), "1, 1 [0.75]"},
		{"the wrong way round within one second", 0, []*insightsv1.EventQuery{view, pricing}, slices.Concat(
			saw("pricing", "ann", 100*time.Millisecond), saw("home", "ann", 850*time.Millisecond),
		), "1, 0 []"},
		{"two kinds at the same moment", 0, []*insightsv1.EventQuery{view, click}, slices.Concat(done("click", "ann", 0), done("page_view", "ann", 0)), "1, 1 [0]"},
		{"two kinds at the same moment, the other way round", 0, []*insightsv1.EventQuery{click, view}, slices.Concat(done("click", "ann", 0), done("page_view", "ann", 0)), "1, 1 [0]"},
		{"two at the same moment", 0, []*insightsv1.EventQuery{buy, buy}, twoAtOnce, "20, 20 " + twenty("0")},
		{"any page and one of them at the same moment", 0, []*insightsv1.EventQuery{view, pricing}, homeAndPricing, "20, 20 " + twenty("0")},
		{"one page and any of them at the same moment", 0, []*insightsv1.EventQuery{pricing, view}, homeAndPricing, "20, 20 " + twenty("0")},
		{"a click and the page it opened at the same moment", 0, []*insightsv1.EventQuery{view, click, view}, clickAndView,
			"20, 20 " + twenty("60") + ", 20 " + twenty("0")},
		{"with a time limit", hour, []*insightsv1.EventQuery{buy, buy}, slices.Concat(
			done("purchase", "just in time", 0, hour), done("purchase", "too late", 0, hour+time.Millisecond),
			done("purchase", "from a later start", 0, 2*hour, 2*hour+30*minute),
		), "3, 2 [1800 3600]"},
		{"three steps with a time limit", hour, []*insightsv1.EventQuery{buy, buy, buy},
			done("purchase", "ann", 0, 50*minute, 70*minute, 100*minute), "1, 1 [1200], 1 [1800]"},
		{"two kinds with a time limit", hour, []*insightsv1.EventQuery{view, click}, slices.Concat(
			done("page_view", "from a later start", 0, 2*hour, 2*hour+10*minute), done("click", "from a later start", 2*hour+30*minute),
			done("page_view", "at the first try", 0, 30*minute), done("click", "at the first try", 40*minute, 50*minute),
		), "2, 2 [1800 2400]"},
		// 35 years, which are more places than 64 bits hold. What is left of them there is a fifth of a second.
		{"with a limit longer than the range", 1_099_511_628 * time.Second, []*insightsv1.EventQuery{buy, buy}, slices.Concat(
			done("purchase", "once", 0), done("purchase", "twice", 0, 24*hour),
		), "2, 1 [86400]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			if got := funnel(t, e, project, funnelReq(tc.window, tc.steps...)); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// Somebody counts under the breakdown value of their first event that fits a step, with their times.
func TestIntegration_FunnelTakesAnEventForOneStepInABreakdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	at := utc(3, 4, 10, 0)
	saw := func(page, user, via string, after time.Duration) action {
		return action{kind: "page_view", user: user, at: at.Add(after), props: []string{"page", page, "via", via}}
	}
	insertActions(t, ch.Conn, "acme",
		saw("home", "ann", "ad", 0), saw("pricing", "ann", "email", time.Minute),
		saw("pricing", "bob", "email", 0), saw("home", "bob", "ad", time.Minute),
		saw("pricing", "cat", "email", 0), saw("pricing", "cat", "ad", 2*time.Minute),
	)
	req := funnelReq(0, funnelStep("page_view"), funnelStep("page_view", equals("page", "pricing")))
	req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("via")}.Build()})
	if got, want := funnel(t, insights.NewExecutor(ch.Conn), "acme", req), "ad: 1, 1 [60]; email: 2, 1 [120]"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// An event that arrived twice is still one event.
func TestIntegration_FunnelTakesACopyForTheSameEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	// The copies have to stay apart for as long as the test asks.
	if err := ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	once := action{kind: "purchase", user: "ann", at: utc(3, 4, 10, 0), id: "00000000-0000-0000-0000-000000000001"}
	insertActions(t, ch.Conn, "acme", once)
	insertActions(t, ch.Conn, "acme", once)
	var stored uint64
	if err := ch.Conn.QueryRow(t.Context(), "SELECT count() FROM events").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 2 {
		t.Fatalf("%d events are stored, so this shows nothing about copies", stored)
	}
	req := funnelReq(0, funnelStep("purchase"), funnelStep("purchase"))
	if got, want := funnel(t, insights.NewExecutor(ch.Conn), "acme", req), "1, 0 []"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Random people in random funnels, with and without steps that can share an event, against a search that tries every
// start.
func TestIntegration_FunnelAgreesWithTryingEveryStart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	random := rand.New(rand.NewPCG(3, 4))
	at := utc(3, 4, 10, 0)
	seconds := func(n int) time.Duration { return time.Duration(n) * time.Second }
	pages := []string{"home", "pricing", "docs"}
	people := map[string][]action{}
	var events []action
	for i := range 300 {
		user := fmt.Sprintf("user-%d", i)
		moments := random.Perm(60)[:1+random.IntN(8)] // no two in the same second
		slices.Sort(moments)
		for _, n := range moments {
			event := action{kind: "page_view", user: user, at: at.Add(seconds(n)), props: []string{"page", pages[random.IntN(len(pages))]}}
			if random.IntN(3) == 0 {
				event.kind = "click"
			}
			people[user] = append(people[user], event)
		}
		events = append(events, people[user]...)
	}
	insertActions(t, ch.Conn, "acme", events...)

	type step struct {
		query *insightsv1.EventQuery
		fits  func(action) bool
	}
	onPage := func(page string) func(action) bool { return func(a action) bool { return a.props[1] == page } }
	steps := []step{
		{funnelStep("page_view"), func(a action) bool { return a.kind == "page_view" }},
		{funnelStep("click"), func(a action) bool { return a.kind == "click" }},
		{funnelStep("page_view", equals("page", "pricing")), func(a action) bool { return a.kind == "page_view" && a.props[1] == "pricing" }},
		{funnelStep("", equals("page", "home")), onPage("home")},
	}
	for range 40 {
		window := seconds(10 * random.IntN(4)) // none if 0
		picked := make([]step, 2+random.IntN(3))
		for i := range picked {
			picked[i] = steps[random.IntN(len(steps))]
		}
		queries := make([]*insightsv1.EventQuery, len(picked))
		names := make([]string, len(picked))
		for i, s := range picked {
			queries[i] = s.query
			names[i] = strings.Join(strings.Fields(fmt.Sprint(s.query.GetEvent())), " ")
		}

		reached, took := make([]int, len(picked)), make([][]float64, len(picked))
		for _, events := range people {
			var best []time.Time
			for i, start := range events {
				if !picked[0].fits(start) {
					continue
				}
				times := []time.Time{start.at}
				for _, a := range events[i+1:] {
					if len(times) < len(picked) && picked[len(times)].fits(a) && (window == 0 || a.at.Sub(start.at) <= window) {
						times = append(times, a.at)
					}
				}
				if len(times) > len(best) {
					best = times
				}
			}
			for i, moment := range best {
				reached[i]++
				if i > 0 {
					took[i] = append(took[i], moment.Sub(best[i-1]).Seconds())
				}
			}
		}
		want := make([]string, len(picked))
		for i := range picked {
			want[i] = strconv.Itoa(reached[i])
			if i > 0 {
				want[i] += fmt.Sprintf(" of %.3f", average(took[i]))
			}
		}

		resp, err := insights.ExecuteQuery(t.Context(), e, "acme", funnelReq(window, queries...), utc(3, 20, 0, 0))
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, len(picked))
		for i, s := range resp.GetFunnel().GetSeries()[0].GetSteps() {
			got[i] = fmt.Sprint(s.GetTotal())
			if i > 0 {
				got[i] += fmt.Sprintf(" of %.3f", s.GetTiming().GetAvg().AsDuration().Seconds())
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s within %s:\ngot  %v\nwant %v", strings.Join(names, ", then "), window, got, want)
		}
	}
}

func average(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}
