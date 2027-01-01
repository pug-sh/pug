package insights_test

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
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

func moreThan(property, value string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String(value),
	}.Build()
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

func askFunnel(t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest) *insightsv1.FunnelResult {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, project, req, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetFunnel()
}

// funnel asks req, and writes each step as how many people reached it and the seconds it took each of them,
// so a step has as many times as people.
func funnel(t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest) string {
	t.Helper()
	return funnelText(askFunnel(t, e, project, req))
}

// neverThere names the series of those who never got to the step whose values a split goes by. It sorts behind every
// value, since that series is the last one.
const neverThere = "~never there"

func funnelText(result *insightsv1.FunnelResult) string {
	var lines []string
	for _, series := range result.GetSeries() {
		var steps []string
		for i, step := range series.GetSteps() {
			text := fmt.Sprint(step.GetTotal())
			if i > 0 {
				text += fmt.Sprint(" ", step.GetTiming().GetSampleSeconds())
			}
			steps = append(steps, text)
		}
		line := strings.Join(steps, ", ")
		for _, property := range slices.Sorted(maps.Keys(series.GetBreakdown())) {
			line = series.GetBreakdown()[property] + ": " + line
		}
		if series.GetBeforeBreakdownStep() {
			line = neverThere + ": " + line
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

// Somebody counts under the breakdown value of their first step, with their times.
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

// withID is a under the n-th of some ids. Events of one moment are read in their order.
func (a action) withID(n int) action {
	a.id = fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
	return a
}

// What somebody did before their first step doesn't decide which value they are under, and whoever never took it is under
// none.
func TestIntegration_ASplitFunnelGoesByTheFirstStep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	did := func(kind, page, user, via string, after time.Duration) action {
		return action{kind: kind, user: user, at: utc(3, 4, 10, 0).Add(after), props: []string{"page", page, "via", via}}
	}
	view, pricing, buy := funnelStep("page_view"), funnelStep("page_view", equals("page", "pricing")), funnelStep("purchase")
	for i, tc := range []struct {
		name   string
		steps  []*insightsv1.EventQuery
		events []action
		want   string
	}{
		{"a later step came before it", []*insightsv1.EventQuery{view, buy}, []action{
			did("purchase", "", "ann", "email", 0), did("page_view", "home", "ann", "ad", time.Hour), did("purchase", "", "ann", "", time.Hour+time.Minute),
			did("purchase", "", "bob", "", 0), did("page_view", "home", "bob", "search", time.Minute),
			did("purchase", "", "cat", "post", 0),
		}, "ad: 1, 1 [60]; search: 1, 0 []"},
		{"an event can fit both steps", []*insightsv1.EventQuery{pricing, view}, []action{
			did("page_view", "home", "ann", "email", 0), did("page_view", "pricing", "ann", "ad", time.Minute), did("page_view", "home", "ann", "", 3*time.Minute),
			did("page_view", "home", "bob", "post", 0),
		}, "ad: 1, 1 [120]"},
		{"two at one moment", []*insightsv1.EventQuery{view, buy}, []action{
			did("page_view", "home", "ann", "post", 0).withID(1), did("page_view", "home", "ann", "ad", 0).withID(2), did("purchase", "", "ann", "", time.Minute),
			did("page_view", "home", "bob", "ad", 0).withID(3), did("page_view", "home", "bob", "post", 0).withID(4), did("purchase", "", "bob", "", time.Minute),
			did("page_view", "home", "cat", "post", 100*time.Millisecond), did("page_view", "home", "cat", "ad", 900*time.Millisecond),
		}, "ad: 2, 2 [60 60]; post: 1, 0 []"},
		{"nobody took it", []*insightsv1.EventQuery{view, buy}, []action{did("purchase", "", "ann", "ad", 0)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			if got := funnel(t, insights.NewExecutor(ch.Conn), project, splitFunnel(funnelReq(0, tc.steps...), 0, "via")); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// With breakdown_step, somebody is under what they had the first time they got to that step, after the ones before it.
// Whoever never got there is in a series of their own, apart from those who had no value there.
func TestIntegration_ASplitFunnelGoesByALaterStep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	did := func(kind, method, user string, after time.Duration) action {
		return action{kind: kind, user: user, at: utc(3, 4, 10, 0).Add(after), props: []string{"method", method, "order_id", "1"}}
	}
	order := func(id string, a action) action {
		a.props[3] = id
		return a
	}
	welcomed := func(method, user string, after time.Duration) action {
		a := did("page_view", method, user, after)
		a.props = append(a.props, "$pathname", "/welcome")
		return a
	}
	const minute, hour = time.Minute, time.Hour
	cart, start, pay := funnelStep("cart"), funnelStep("start"), funnelStep("pay")
	card := funnelStep("start", equals("method", "card"))
	fourSteps := func() *insightsv1.QueryRequest { return funnelReq(0, cart, start, funnelStep("check"), pay) }
	oneStepShort := []action{ // ann gets there without a value, and bob only to the step before
		did("cart", "", "ann", 0), did("start", "", "ann", minute), did("check", "", "ann", 3*minute),
		did("cart", "", "bob", 0), did("start", "", "bob", 5*minute),
	}
	const oneStepShortWant = ": 1, 1 [60], 1 [120], 0 []; ~never there: 1, 1 [], 0 [], 0 []"
	for i, tc := range []struct {
		name   string
		req    *insightsv1.QueryRequest
		events []action
		want   string
	}{
		{"twice there, with two values", funnelReq(0, cart, start, pay), []action{
			did("cart", "", "ann", 0), did("start", "card", "ann", minute), did("start", "upi", "ann", 2*minute), did("pay", "", "ann", 3*minute),
			did("cart", "", "bob", 0), did("start", "upi", "bob", minute), did("pay", "", "bob", 2*minute),
			did("cart", "", "cat", 0), did("start", "upi", "cat", 3*minute),
		}, "card: 1, 1 [60], 1 [120]; upi: 2, 2 [60 180], 1 [60]"},
		{"twice in one moment", funnelReq(0, cart, start, pay), []action{
			did("cart", "", "ann", 0), did("start", "upi", "ann", minute).withID(1), did("start", "card", "ann", minute).withID(2),
			did("cart", "", "bob", 0), did("start", "card", "bob", minute).withID(3), did("start", "upi", "bob", minute).withID(4),
		}, "card: 2, 2 [60 60], 0 []"},
		{"there before they began", funnelReq(0, cart, start, pay), []action{
			did("start", "card", "ann", 0), did("cart", "", "ann", minute), did("start", "upi", "ann", 2*minute), did("pay", "", "ann", 3*minute),
		}, "upi: 1, 1 [60], 1 [60]"},
		{"there, but not in the time it counts for", funnelReq(hour, cart, start, pay), []action{
			did("cart", "", "ann", 0), did("start", "card", "ann", 2*hour),
			did("cart", "", "ann", 3*hour), did("start", "upi", "ann", 3*hour+minute), did("pay", "", "ann", 3*hour+2*minute),
		}, "card: 1, 1 [60], 1 [60]"},
		{"never there, or without a value", funnelReq(0, cart, start, pay), []action{
			did("cart", "upi", "ann", 0),
			did("cart", "upi", "bob", 0), did("pay", "upi", "bob", minute),
			did("cart", "upi", "cat", 0), did("start", "", "cat", minute),
			did("start", "upi", "dan", 0), did("pay", "upi", "dan", minute),
		}, ": 1, 1 [60], 0 []; ~never there: 2, 0 [], 0 []"},
		{"one step short", fourSteps(), oneStepShort, oneStepShortWant},
		{"one step short, by try", byTry(fourSteps(), "order_id"), oneStepShort, oneStepShortWant},
		{"nobody got there", funnelReq(0, cart, start, pay), []action{did("cart", "upi", "ann", 0)}, "~never there: 1, 0 [], 0 []"},
		{"nobody began", funnelReq(0, cart, start, pay), []action{did("start", "upi", "ann", 0)}, ""},
		// Steps of different kinds go by whole seconds, so ann started after she had something in the cart.
		{"within one second", funnelReq(0, cart, start, pay), []action{
			did("start", "card", "ann", 100*time.Millisecond), did("cart", "", "ann", 900*time.Millisecond), did("start", "upi", "ann", minute),
		}, "card: 1, 1 [59.1], 0 []"},
		{"an event that fits the step before it too", funnelReq(0, start, start, pay), []action{
			did("start", "card", "ann", 0), did("start", "upi", "ann", minute), did("pay", "", "ann", 2*minute),
			did("start", "card", "bob", 0),
		}, "upi: 1, 1 [60], 1 [60]; ~never there: 1, 0 [], 0 []"},
		{"the third of steps that can share an event", funnelReq(0, start, card, start, pay), []action{
			did("start", "card", "ann", 0), did("start", "upi", "ann", minute), did("start", "card", "ann", 2*minute),
			did("start", "cash", "ann", 3*minute), did("start", "upi", "ann", 4*minute),
		}, "cash: 1, 1 [120], 1 [60], 0 []"},
		{"a saved event, by the first of its events that came", funnelReq(0, cart, signedUp(), pay), []action{
			did("cart", "", "ann", 0), did("account_created", "card", "ann", minute), welcomed("upi", "ann", 2*minute), did("pay", "", "ann", 3*minute),
			did("cart", "", "bob", 0), welcomed("upi", "bob", minute),
			did("cart", "", "cat", 0), did("page_view", "cash", "cat", minute),
		}, "card: 1, 1 [60], 1 [120]; upi: 1, 1 [60], 0 []; ~never there: 1, 0 [], 0 []"},
		{"a saved event that fits the step before it too", funnelReq(0, funnelStep("page_view"), signedUp(), pay), []action{
			welcomed("card", "ann", 0), did("account_created", "upi", "ann", minute), did("pay", "", "ann", 2*minute),
			welcomed("card", "bob", 0),
		}, "upi: 1, 1 [60], 1 [60]; ~never there: 1, 0 [], 0 []"},
		{"after a saved event", funnelReq(0, cart, signedUp(), start, pay), []action{
			did("cart", "", "ann", 0), did("start", "card", "ann", minute), welcomed("cash", "ann", 2*minute), did("start", "upi", "ann", 3*minute),
		}, "upi: 1, 1 [120], 1 [60], 0 []"},
		{"by try", byTry(funnelReq(0, cart, start, pay), "order_id"), []action{
			did("cart", "", "ann", 0), did("start", "card", "ann", minute), did("pay", "", "ann", 2*minute),
			order("2", did("cart", "", "ann", 0)), order("2", did("start", "upi", "ann", 3*minute)), order("2", did("start", "card", "ann", 4*minute)),
			order("3", did("cart", "", "ann", 5*minute)),
			order("", did("cart", "", "ann", 0)), order("", did("start", "cash", "ann", minute)),
		}, "card: 1, 1 [60], 1 [60]; upi: 1, 1 [180], 0 []; ~never there: 1, 0 [], 0 []"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			splitFunnel(tc.req, 0, "method").GetSpec().SetBreakdownStep(int32(len(tc.req.GetSpec().GetEvents()) - 1))
			if got := funnel(t, insights.NewExecutor(ch.Conn), project, tc.req); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// "$others" stands for the rest, whose times nobody works out. A value of that name is part of it, and has none either.
func TestIntegration_TheRestOfASplitFunnelHasNoTimes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	var events []action
	for user, via := range map[string]string{"ann": "ad", "bob": "ad", "cat": "ad", "dan": "email", "eve": "email", "fay": "$others"} {
		for minute, kind := range []string{"visit", "page_view", "purchase"} {
			events = append(events, action{kind: kind, user: user, at: utc(3, 4, 10, minute), props: []string{"via", via, "page", "home", "attempt_id", "1"}})
		}
	}
	events = append(events, action{kind: "visit", user: "gus", at: utc(3, 4, 10, 0), props: []string{"via", "post", "attempt_id", "1"}})
	insertActions(t, ch.Conn, "acme", events...)
	ask := func() *insightsv1.QueryRequest { return funnelReq(0, funnelStep("page_view"), funnelStep("purchase")) }
	// By the values of the second step, whoever never got to it isn't part of the rest.
	bySecond := func(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
		req.GetSpec().SetEvents(slices.Insert(req.GetSpec().GetEvents(), 0, funnelStep("visit")))
		req.GetSpec().SetBreakdownStep(2)
		return req
	}
	const bySecondWant = "$others: 3, 3 [], 3 []; ad: 3, 3 [60 60 60], 3 [60 60 60]; ~never there: 1, 0 [], 0 []"
	for _, tc := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want string
	}{
		{"with others", splitFunnel(ask(), 1, "via"), "$others: 3, 3 []; ad: 3, 3 [60 60 60]"},
		{"with others, by try", splitFunnel(byTry(ask(), "attempt_id"), 1, "via"), "$others: 3, 3 []; ad: 3, 3 [60 60 60]"},
		{"alone", splitFunnel(ask(), 0, "via"), "$others: 1, 1 []; ad: 3, 3 [60 60 60]; email: 2, 2 [60 60]"},
		{"with others, by a later step", bySecond(splitFunnel(ask(), 1, "via")), bySecondWant},
		{"with others, by a later step and by try", bySecond(splitFunnel(byTry(ask(), "attempt_id"), 1, "via")), bySecondWant},
		{"beside another value", splitFunnel(ask(), 0, "page", "via"), "$others: home: 1, 1 [60]; ad: home: 3, 3 [60 60 60]; email: home: 2, 2 [60 60]"},
	} {
		if got := funnel(t, insights.NewExecutor(ch.Conn), "acme", tc.req); got != tc.want {
			t.Errorf("%s:\ngot  %s\nwant %s", tc.name, got, tc.want)
		}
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

// Whoever starts within the dates has the whole time limit to finish, after the dates too. funnelReq's end on March 16, and
// it is March 20.
func TestIntegration_AFunnelCountsWhoFinishesAfterTheDates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	did := func(kind, user string, at time.Time) action {
		return action{kind: kind, user: user, at: at, props: []string{"attempt_id", "1", "via", kind + " via"}}
	}
	open, add, buy := funnelStep("app_open"), funnelStep("add_to_cart"), funnelStep("purchase")
	const day, second = 24 * time.Hour, time.Second
	for i, tc := range []struct {
		name       string
		limit      time.Duration
		steps      []*insightsv1.EventQuery
		events     []action
		want       string
		wantEvents string // by try
	}{
		{"two days later, and after the limit", 3 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 10, 0)), did("purchase", "ann", utc(3, 17, 10, 0)),
			did("app_open", "bob", utc(3, 15, 10, 0)), did("purchase", "bob", utc(3, 18, 10, 1)),
		}, "2, 1 [172800]", "2 without 0, 2 without 0"},
		{"to the second", day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 23, 59)), did("purchase", "ann", utc(3, 16, 23, 59)),
			did("app_open", "bob", utc(3, 15, 23, 59)), did("purchase", "bob", utc(3, 16, 23, 59).Add(second)),
		}, "2, 1 [86400]", "2 without 0, 2 without 0"},
		{"nobody starts after the dates", 3 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 16, 0, 0)), did("purchase", "ann", utc(3, 16, 1, 0)),
			did("app_open", "bob", utc(3, 15, 23, 59)), did("app_open", "bob", utc(3, 17, 0, 0)), did("purchase", "bob", utc(3, 19, 0, 0)),
		}, "1, 0 []", "1 without 0, 1 without 0"},
		{"every later step", 3 * day, []*insightsv1.EventQuery{open, add, buy}, []action{
			did("app_open", "ann", utc(3, 15, 10, 0)), did("add_to_cart", "ann", utc(3, 16, 10, 0)), did("purchase", "ann", utc(3, 17, 10, 0)),
			did("app_open", "bob", utc(3, 15, 10, 0)), did("purchase", "bob", utc(3, 16, 10, 0)), did("add_to_cart", "bob", utc(3, 17, 10, 0)),
		}, "2, 2 [86400 172800], 1 [86400]", "2 without 0, 2 without 0, 2 without 0"},
		{"the same step again", 3 * day, []*insightsv1.EventQuery{buy, buy}, []action{
			did("purchase", "ann", utc(3, 15, 10, 0)), did("purchase", "ann", utc(3, 16, 10, 0)),
			did("purchase", "bob", utc(3, 16, 10, 0)), did("purchase", "bob", utc(3, 17, 10, 0)),
			did("purchase", "cat", utc(3, 15, 10, 0)),
		}, "2, 1 [86400]", "2 without 0, 5 without 0"},
		{"a limit longer than the dates", 30 * day, []*insightsv1.EventQuery{buy, buy}, []action{
			did("purchase", "ann", utc(3, 2, 0, 0)), did("purchase", "ann", utc(3, 19, 0, 0)), // 17 days, and the dates are 14
		}, "1, 1 [1.4688e+06]", "1 without 0, 2 without 0"},
		{"nothing dated after now", 7 * day, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 0, 0)), did("purchase", "ann", utc(3, 19, 23, 59)),
			did("app_open", "bob", utc(3, 15, 0, 0)), did("purchase", "bob", utc(3, 20, 0, 0)),
		}, "2, 1 [431940]", "2 without 0, 1 without 0"},
		{"without a limit, the funnel ends with its dates", 0, []*insightsv1.EventQuery{open, buy}, []action{
			did("app_open", "ann", utc(3, 15, 10, 0)), did("purchase", "ann", utc(3, 16, 0, 0)),
			did("app_open", "bob", utc(3, 15, 10, 0)), did("purchase", "bob", utc(3, 15, 11, 0)),
		}, "2, 1 [3600]", "2 without 0, 1 without 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			if got := funnel(t, e, project, funnelReq(tc.limit, tc.steps...)); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
			result := askFunnel(t, e, project, byTry(funnelReq(tc.limit, tc.steps...), "attempt_id"))
			if got := funnelText(result); got != tc.want {
				t.Errorf("by try:\ngot  %s\nwant %s", got, tc.want)
			}
			if got := stepEvents(result); got != tc.wantEvents {
				t.Errorf("the steps have %s events, want %s", got, tc.wantEvents)
			}
			// All of them are under what their first step had, not under what a later one did.
			value := tc.steps[0].GetEvent().GetKind() + " via: "
			if got := funnel(t, e, project, splitFunnel(funnelReq(tc.limit, tc.steps...), 0, "via")); got != value+tc.want {
				t.Errorf("split:\ngot  %s\nwant %s", got, value+tc.want)
			}
		})
	}
}

// As long as somebody who started in time can still finish, the answer says until when. Dates that go on until now never
// say it, and "now" was a moment ago when the server gets them.
func TestIntegration_AFunnelSaysUntilWhenItCanRise(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	e := insights.NewExecutor(testutil.SetupClickHouse(t).Conn)
	const day = 24 * time.Hour
	to := utc(3, 16, 0, 0)
	for _, tc := range []struct {
		name  string
		limit time.Duration
		now   time.Time
		want  time.Time
	}{
		{"a day after the dates", 3 * day, utc(3, 17, 0, 0), utc(3, 19, 0, 0)},
		{"a second before the limit is over", 3 * day, utc(3, 19, 0, 0).Add(-time.Second), utc(3, 19, 0, 0)},
		{"once it is over", 3 * day, utc(3, 19, 0, 0), time.Time{}},
		{"dates that end now", 3 * day, to, time.Time{}},
		{"that ended two minutes ago", 3 * day, to.Add(2 * time.Minute), time.Time{}},
		{"that ended just before", 3 * day, to.Add(2*time.Minute + time.Second), utc(3, 19, 0, 0)},
		{"that end tomorrow", 3 * day, to.Add(-day), time.Time{}},
		{"without a limit", 0, utc(3, 17, 0, 0), time.Time{}},
	} {
		for _, tries := range []bool{false, true} {
			req := funnelReq(tc.limit, funnelStep("app_open"), funnelStep("purchase"))
			if tries {
				byTry(req, "attempt_id")
			}
			resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			var got time.Time
			if resp.GetFunnel().HasFinalTime() {
				got = resp.GetFunnel().GetFinalTime().AsTime()
			}
			if !got.Equal(tc.want) {
				t.Errorf("%s, by try %v: it can rise until %v, want %v", tc.name, tries, got, tc.want)
			}
		}
	}
}

// Random events in random funnels, by person and by try, whole and split, with and without saved events and steps that can
// share an event, against a search that tries every start. A split is by the values of any step but the last. The list of a
// funnel's people has to have exactly those the search finds between two steps, of all values or of one.
func TestIntegration_FunnelAgreesWithTryingEveryStart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	people := profiles.NewService(nil, ch.Conn).WithLimitedReader(e)

	random, listed := rand.New(rand.NewPCG(3, 4)), rand.New(rand.NewPCG(5, 6))
	steppedBy, saves := rand.New(rand.NewPCG(7, 8)), rand.New(rand.NewPCG(9, 10))
	seconds := func(n int) time.Duration { return time.Duration(n) * time.Second }
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	var events []action
	profileOf := map[string]string{}
	for i := range 300 {
		person := fmt.Sprintf("person-%d", i)
		ids := []string{person}
		profileOf[person] = person
		if i%5 == 0 {
			ids = append(ids, "visitor-"+person)
			knowAs(t, ch, "acme", person, ids[1])
			profileOf[person] = "profile-" + person
		}
		for _, n := range random.Perm(90)[:1+random.IntN(10)] { // no two in the same second
			did := action{
				kind: pick("page_view", "page_view", "click"), user: pick(ids...), at: utc(3, 4, 10, 0).Add(seconds(n)),
				amount: []any{nil, 20.0, 60.0}[random.IntN(3)],
			}
			page, attempt := pick("home", "pricing", "docs"), pick("", "1", "2", "3")
			for range 1 + random.IntN(4)/3 { // but some twice in one moment, under other values
				did.id = uuid.NewSHA1(uuid.Nil, []byte(strconv.Itoa(len(events)))).String()
				did.props = []string{
					"page", page, "attempt_id", attempt,
					"via", pick("", "ad", "ad", "email", "post", "search", "app"), "plan", pick("free", "pro"),
				}
				events = append(events, did)
			}
		}
	}
	insertActions(t, ch.Conn, "acme", events...)
	prop := func(a action, name string) string { return a.props[slices.Index(a.props, name)+1] }
	slices.SortStableFunc(events, func(a, b action) int { // of two in one moment, the one with the smaller values counts
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(prop(a, "via"), prop(b, "via")), cmp.Compare(prop(a, "plan"), prop(b, "plan")))
	})
	// Unless steps can share an event and a later one splits them, since which of the two came first goes by their ids then
	// (placesExpr). Every funnel here that a later step splits has such steps.
	// Two of one moment whose ids have the same number are one event to such a funnel, and two to the search below. None of
	// this seed's matters, but another seed or other events can put a funnel off by one.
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
		{funnelStep("click", moreThan("amount", "50")), func(a action) bool { return a.kind == "click" && a.amount == 60.0 }},
	}
	saved := step{ // some events fit two of its three
		insightsv1.EventQuery_builder{Event: funnelStep(signedUpKind).GetEvent(), OneOf: []*commonv1.EventFilter{
			steps[2].query.GetEvent(), steps[4].query.GetEvent(), funnelStep("click", equals("page", "home")).GetEvent(),
		}}.Build(),
		func(a action) bool {
			return steps[2].fits(a) || steps[4].fits(a) || a.kind == "click" && prop(a, "page") == "home"
		},
	}
	for round := range 120 {
		window := seconds(15 * random.IntN(4)) // none if 0
		picked := make([]step, 2+random.IntN(3))
		queries := make([]*insightsv1.EventQuery, len(picked))
		for i := range picked {
			picked[i] = steps[random.IntN(len(steps))]
			if saves.IntN(5) == 0 {
				picked[i] = saved
			}
			queries[i] = picked[i].query
		}
		req := funnelReq(window, queries...)
		// The events are from the 90 seconds since ten o'clock.
		at := func(n int) time.Time { return utc(3, 4, 10, 0).Add(seconds(n)) }
		to, now := at(30+random.IntN(70)), at(30+random.IntN(100))
		req.SetTimeRange(statsRange(at(random.IntN(20)), to))
		from, end := req.GetTimeRange().GetFrom().AsTime(), to
		if window > 0 && now.After(to) { // the later steps have it after the dates too
			end = slices.MinFunc([]time.Time{to.Add(window), now}, time.Time.Compare)
		}
		tries := round%2 == 1
		if tries {
			byTry(req, "attempt_id")
		}
		split := [][]string{nil, {"via"}, {"via", "plan"}}[round%3]
		limit := 1 + random.IntN(8)
		by := 1 // the step that the values come from
		if split != nil {
			splitFunnel(req, int32(limit), split...)
			if by += steppedBy.IntN(len(picked) - 1); by > 1 || steppedBy.IntN(2) == 0 {
				req.GetSpec().SetBreakdownStep(int32(by))
			}
		}

		// The events that belong together, and how many each step has.
		type unit struct{ person, attempt string }
		units := map[unit][]action{}
		all, skipped := make([]int, len(picked)), make([]int, len(picked))
		starts := func(a action) bool { return picked[0].fits(a) && a.at.Before(to) }
		for _, a := range events {
			if a.at.Before(from) || !a.at.Before(end) {
				continue
			}
			u, fits := unit{person: strings.TrimPrefix(a.user, "visitor-")}, false
			if tries {
				u.attempt = prop(a, "attempt_id")
			}
			for i, s := range picked {
				if i == 0 && starts(a) || i > 0 && s.fits(a) {
					fits = true
					all[i]++
					if u.attempt == "" {
						skipped[i]++
					}
				}
			}
			if fits && (u.attempt != "" || !tries) {
				units[u] = append(units[u], a)
			}
		}

		type part struct {
			reached []int
			took    [][]float64
		}
		parts := map[string]*part{}
		type run struct {
			unit
			level int
			part  string
			began time.Time
		}
		var runs []run
		for of, own := range units {
			if by > 1 {
				slices.SortStableFunc(own, func(a, b action) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(places[a.id], places[b.id])) })
			}
			var best []time.Time
			for i, start := range own {
				if !starts(start) {
					continue
				}
				times := []time.Time{start.at}
				for _, a := range own[i+1:] {
					if len(times) < len(picked) && picked[len(times)].fits(a) && (window == 0 || a.at.Sub(start.at) <= window) {
						times = append(times, a.at)
					}
				}
				if len(times) > len(best) {
					best = times
				}
			}
			if split != nil && best == nil {
				continue // without a first step, it is under no value
			}
			name := ""
			if split != nil && len(best) < by {
				name = neverThere
			} else if split != nil {
				// The event that first got them there, after the steps before it and however long that took.
				first := slices.IndexFunc(own, starts)
				for _, s := range picked[1:by] {
					first += 1 + slices.IndexFunc(own[first+1:], s.fits)
				}
				var values []string
				for _, property := range split {
					values = append(values, prop(own[first], property))
				}
				name = strings.Join(values, "\x00")
			}
			if best != nil {
				runs = append(runs, run{of, len(best), name, own[slices.IndexFunc(own, picked[0].fits)].at})
			}
			if parts[name] == nil {
				parts[name] = &part{make([]int, len(picked)), make([][]float64, len(picked))}
			}
			for i, moment := range best {
				parts[name].reached[i]++
				if i > 0 {
					parts[name].took[i] = append(parts[name].took[i], moment.Sub(best[i-1]).Seconds())
				}
			}
		}

		want := map[string]string{}
		if p := parts[neverThere]; p != nil {
			want[neverThere] = strings.Trim(strings.ReplaceAll(fmt.Sprint(p.reached), " ", ", "), "[]")
			delete(parts, neverThere)
		}
		largest := slices.SortedFunc(maps.Keys(parts), func(a, b string) int {
			return cmp.Or(cmp.Compare(parts[b].reached[by-1], parts[a].reached[by-1]), cmp.Compare(a, b))
		})
		others := make([]int, len(picked)) // of the values beyond the limit, added up and without times
		for i, name := range largest {
			p := parts[name]
			if split != nil && i >= limit {
				for j, n := range p.reached {
					others[j] += n
				}
				continue
			}
			var line []string
			for j, n := range p.reached {
				text := strconv.Itoa(n)
				if j > 0 && (p.reached[1] > 0 || split == nil) {
					text += fmt.Sprintf(" of %.3f", average(p.took[j]))
				}
				line = append(line, text)
			}
			want[name] = strings.Join(line, ", ")
		}
		if split != nil && len(largest) > limit {
			var line []string
			for _, n := range others {
				line = append(line, strconv.Itoa(n))
			}
			want[strings.Join(slices.Repeat([]string{"$others"}, len(split)), "\x00")] = strings.Join(line, ", ")
		}

		resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, now)
		if err != nil {
			t.Fatal(err)
		}
		result, got := resp.GetFunnel(), map[string]string{}
		var names []string
		for _, series := range result.GetSeries() {
			var values, line []string
			for _, property := range split {
				values = append(values, series.GetBreakdown()[property])
			}
			for _, s := range series.GetSteps() {
				text := fmt.Sprint(s.GetTotal())
				if s.HasTiming() {
					text += fmt.Sprintf(" of %.3f", s.GetTiming().GetAvg().AsDuration().Seconds())
				}
				line = append(line, text)
			}
			name := strings.Join(values, "\x00")
			if series.GetBeforeBreakdownStep() && len(series.GetBreakdown()) == 0 {
				name = neverThere
			}
			names = append(names, name)
			got[name] = strings.Join(line, ", ")
		}
		var wantEvents []string
		if tries {
			for i := range picked {
				wantEvents = append(wantEvents, fmt.Sprintf("%d without %d", all[i], skipped[i]))
			}
		}
		about := fmt.Sprintf("%d: %v from %s to %s within %s, at %s, by try %v, the largest %d of %v at step %d", round, queries,
			from.Format("04:05"), to.Format("04:05"), window, now.Format("04:05"), tries, limit, split, by)
		if !maps.Equal(got, want) || len(got) != len(names) || !slices.IsSorted(names) {
			t.Errorf("%s:\ngot  %q, in the order %q\nwant %q", about, got, names, want)
		}
		if spec := req.GetSpec(); result.HasBreakdownStep() != spec.HasBreakdownStep() || result.GetBreakdownStep() != spec.GetBreakdownStep() {
			t.Errorf("%s: the answer goes by step %d", about, result.GetBreakdownStep())
		}
		if got, want := stepEvents(result), strings.Join(wantEvents, ", "); got != want || len(result.GetSameProperties()) != round%2 {
			t.Errorf("%s: by %q, the steps have %q events, want %q", about, result.GetSameProperties(), got, want)
		}

		asked := insights.FunnelAt{Min: 1 + listed.IntN(len(picked))}
		asked.Max = asked.Min + listed.IntN(len(picked)-asked.Min+1)
		var only string
		if len(largest) > 0 && split != nil && listed.IntN(2) == 0 {
			only = largest[listed.IntN(len(largest))]
			asked.Breakdown = map[string]string{}
			for i, value := range strings.Split(only, "\x00") {
				asked.Breakdown[split[i]] = value
			}
		}
		slices.SortFunc(runs, func(a, b run) int { return cmp.Or(a.began.Compare(b.began), cmp.Compare(a.attempt, b.attempt)) })
		attempts := map[string][]string{}
		var wantCounts profiles.InsightCounts
		for _, r := range runs {
			if r.level >= asked.Min && r.level <= asked.Max && (asked.Breakdown == nil || r.part == only) {
				attempts[profileOf[r.person]] = append(attempts[profileOf[r.person]], r.attempt)
				wantCounts.Count++
			}
		}
		wantCounts.People = int64(len(attempts))
		var wantPeople, gotPeople []string
		for id, values := range attempts {
			wantPeople = append(wantPeople, personLine(id, int64(len(values)), values, tries))
		}
		list, err := e.FunnelPeople("acme", req, asked, now)
		if err != nil {
			t.Fatalf("%s: people at %+v: %v", about, asked, err)
		}
		page, err := people.List(t.Context(), profiles.ListParams{ProjectID: "acme", PageSize: 1000, Insight: list})
		if err != nil {
			t.Fatalf("%s: list %+v: %v", about, asked, err)
		}
		for _, p := range page {
			gotPeople = append(gotPeople, personLine(p.ID, p.Funnel.Count, p.Funnel.Values, tries))
		}
		slices.Sort(gotPeople)
		slices.Sort(wantPeople)
		if !slices.Equal(gotPeople, wantPeople) {
			t.Errorf("%s, people at %+v:\ngot  %q\nwant %q", about, asked, gotPeople, wantPeople)
		}
		if got, err := people.CountInsight(t.Context(), "acme", list, false); err != nil || got != wantCounts {
			t.Errorf("%s, counts at %+v: got %+v, %v, want %+v", about, asked, got, err, wantCounts)
		}
	}
}

// personLine names a listed person, and in a funnel that counts tries how many of theirs are there and what these go by.
func personLine(id string, count int64, values []string, tries bool) string {
	if !tries {
		return id
	}
	return fmt.Sprintf("%s %d %v", id, count, values)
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
