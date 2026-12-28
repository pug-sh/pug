package insights_test

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// howOftenReq asks how often people did kind from 2 to 16 March 2026.
func howOftenReq(kind string) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
			}.Build()},
		}.Build(),
		TimeRange:   statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

// howOften asks req, and writes the answer as text.
func howOften(t *testing.T, e *insights.Executor, req *insightsv1.QueryRequest) string {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.HasHowOften() {
		t.Fatalf("no how often answer: %v", resp)
	}
	r := resp.GetHowOften()
	number := func(has bool, v float64) string {
		if !has {
			return "none"
		}
		return fmt.Sprintf("%.4g", v)
	}
	return strings.TrimSpace(fmt.Sprintf("%d people, mean %s, median %s, once %s; %s", r.GetPersonCount(),
		number(r.HasMean(), r.GetMean()), number(r.HasMedian(), r.GetMedian()),
		number(r.HasOncePercentage(), r.GetOncePercentage()), insights.DrawnRanges(r.GetRanges())))
}

// did is n events of kind by user, a minute apart.
func did(kind, user string, n int, props ...string) []action {
	events := make([]action, n)
	for i := range events {
		events[i] = action{kind: kind, user: user, at: utc(3, 4, 10, i), props: props}
	}
	return events
}

func TestIntegration_HowOftenTimes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))

	var events []action
	for i, times := range []int{1, 2, 3, 5, 6, 10, 11, 150} {
		events = append(events, did("play", fmt.Sprintf("player-%d", i), times)...)
	}
	for user, times := range map[string]int{"ann": 1, "bob": 1, "cat": 2, "dan": 5} {
		events = append(events, did("buy", user, times)...)
	}
	// The range holds its first instant and not its last.
	events = append(events,
		action{kind: "visit", user: "ann", at: utc(3, 2, 0, 0)},
		action{kind: "visit", user: "ann", at: utc(3, 16, 0, 0).Add(-time.Millisecond)},
		action{kind: "visit", user: "ann", at: utc(3, 2, 0, 0).Add(-time.Millisecond)},
		action{kind: "visit", user: "bob", at: utc(3, 16, 0, 0)},
	)
	events = append(events, did("read", "ann", 2)...)
	events = append(events, did("read", "cookieless-1", 1)...)
	events = append(events, did("read", "crawler", 4, "$bot", "true")...)
	events = append(events, did("share", "ann", 2, "via", "email", "$country", "DE")...)
	events = append(events, did("share", "ann", 1, "via", "link", "$country", "DE")...)
	events = append(events, did("share", "bob", 1, "via", "email", "$country", "US")...)
	insertActions(t, ch.Conn, "acme", events...)
	insertActions(t, ch.Conn, "other", did("play", "player-0", 40)...)

	set := func(req *insightsv1.QueryRequest, change func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
		change(req.GetSpec())
		return req
	}
	for _, tc := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want string
	}{
		{"every range", howOftenReq("play"), "8 people, mean 23.5, median 5.5, once 12.5; " +
			"1 to 1: 1, 2 to 2: 1, 3 to 3: 1, 4 to 5: 1, 6 to 10: 2, 11 to 20: 1, 21 to 50: 0, 51 to 100: 0, 101 to ...: 1"},
		{"an even number of people", howOftenReq("buy"), "4 people, mean 2.25, median 1.5, once 50; 1 to 1: 2, 2 to 2: 1, 3 to 3: 0, 4 to 5: 1"},
		{"the range's ends", howOftenReq("visit"), "1 people, mean 2, median 2, once 0; 1 to 1: 0, 2 to 2: 1"},
		{"nobody", howOftenReq("refund"), "0 people, mean none, median none, once none;"},
		{"without cookieless visitors and bots", howOftenReq("read"), "1 people, mean 2, median 2, once 0; 1 to 1: 0, 2 to 2: 1"},
		{"with cookieless visitors", set(howOftenReq("read"), func(s *insightsv1.InsightQuerySpec) { s.SetIncludeCookieless(true) }),
			"2 people, mean 1.5, median 1.5, once 50; 1 to 1: 1, 2 to 2: 1"},
		{"with bots", set(howOftenReq("read"), func(s *insightsv1.InsightQuerySpec) { s.SetIncludeBots(true) }),
			"2 people, mean 3, median 3, once 0; 1 to 1: 0, 2 to 2: 1, 3 to 3: 0, 4 to 5: 1"},
		{"the event's filter", set(howOftenReq("share"), func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("via", "email")})
		}), "2 people, mean 1.5, median 1.5, once 50; 1 to 1: 1, 2 to 2: 1"},
		{"the report's filter", set(howOftenReq("share"), func(s *insightsv1.InsightQuerySpec) {
			s.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{equals("$country", "DE")}}.Build()})
		}), "1 people, mean 3, median 3, once 0; 1 to 1: 0, 2 to 2: 0, 3 to 3: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := howOften(t, e, tc.req); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// An event that came twice is one time, where it would move somebody from once to twice, and only its newest
// copy counts.
func TestIntegration_HowOftenCountsAnEventOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	// The copies have to stay apart for as long as the test asks.
	if err := ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	const id, corrected = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"
	at := utc(3, 4, 10, 0)
	insertActions(t, ch.Conn, "acme",
		action{kind: "buy", user: "ann", at: at, amount: 20.0, id: id},
		action{kind: "buy", user: "bob", at: at, amount: 500.0, id: corrected, props: []string{"via", "web"}})
	time.Sleep(5 * time.Millisecond) // so that the second ones are newer
	insertActions(t, ch.Conn, "acme",
		action{kind: "buy", user: "ann", at: at, amount: 20.0, id: id},
		action{kind: "buy", user: "bob", at: at, amount: 5.0, id: corrected, props: []string{"via", "app"}})
	var stored uint64
	if err := ch.Conn.QueryRow(t.Context(), "SELECT count() FROM events").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 4 {
		t.Fatalf("%d events are stored, so this shows nothing about copies", stored)
	}

	e := insights.NewExecutor(ch.Conn)
	if got, want := howOften(t, e, howOftenReq("buy")), "2 people, mean 1, median 1, once 100; 1 to 1: 2"; got != want {
		t.Errorf("times: got  %s\nwant %s", got, want)
	}
	if got, want := howOften(t, e, spentReq("buy")), "2 people, mean 12.5, median 12.5, once none; 0 to 20: 1, 20 to 40: 1"; got != want {
		t.Errorf("sums: got  %s\nwant %s", got, want)
	}
	req := howOftenReq("buy")
	req.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("via", "web")})
	if got, want := howOften(t, e, req), "0 people, mean none, median none, once none;"; got != want {
		t.Errorf("an older copy counts where the newest fails a filter: %s", got)
	}
}

// spentReq asks what amount adds up to for each person who did kind.
func spentReq(kind string) *insightsv1.QueryRequest {
	req := howOftenReq(kind)
	req.GetSpec().GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
	req.GetSpec().GetEvents()[0].SetAggregationProperty("amount")
	return req
}

func TestIntegration_HowOftenSums(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	at := utc(3, 4, 10, 0)
	paid := func(kind, user string, amounts ...any) []action {
		events := make([]action, len(amounts))
		for i, amount := range amounts {
			events[i] = action{kind: kind, user: user, at: at.Add(time.Duration(i) * time.Minute), amount: amount}
		}
		return events
	}
	var events []action
	for user, amounts := range map[string][]any{
		// Added up as they are, these come to 29.970000000000002.
		"ann": {9.99, 9.99, 9.99},
		"bob": {int64(12), "7.98"},
		"cat": {9.99, "a lot", nil},
		// Nothing to add up.
		"dan": {"a lot"},
		"eve": {nil},
	} {
		events = append(events, paid("buy", user, amounts...)...)
	}
	for user, amounts := range map[string][]any{
		"ann": {-19.99}, "bob": {0.1, 0.2, -0.3}, "cat": {19.99}, "dan": {19.99, 19.99}, "eve": {39.98, -39.98},
	} {
		events = append(events, paid("pay", user, amounts...)...)
	}
	events = append(events, paid("log", "ann", 1.7e308, 1.7e308)...) // more than a number can be
	events = append(events, paid("log", "bob", "inf", "nan", 3.0)...)
	events = append(events, paid("tip", "cookieless-1", 5.0)...)
	events = append(events, paid("tip", "ann", 8.0)...)
	insertActions(t, ch.Conn, "acme", events...)

	tips := spentReq("tip")
	tips.GetSpec().SetIncludeCookieless(true)
	for _, tc := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want string
	}{
		{"whoever has a number", spentReq("buy"), "3 people, mean 19.98, median 19.98, once none; 0 to 10: 1, 10 to 20: 1, 20 to 30: 1"},
		{"refunds", spentReq("pay"), "5 people, mean 7.996, median 0, once none; -20 to -10: 1, -10 to 0: 0, 0 to 10: 2, 10 to 20: 1, 20 to 30: 0, 30 to 40: 1"},
		{"numbers too large", spentReq("log"), "1 people, mean 3, median 3, once none; 2 to 4: 1"},
		{"nobody with a number", spentReq("read"), "0 people, mean none, median none, once none;"},
		{"without cookieless visitors", spentReq("tip"), "1 people, mean 8, median 8, once none; 5 to 10: 1"},
		{"with cookieless visitors", tips, "2 people, mean 6.5, median 6.5, once none; 4 to 6: 1, 6 to 8: 0, 8 to 10: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := howOften(t, e, tc.req); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// Every number is the one that adding up the events by hand gives, whatever the sums look like.
func TestIntegration_HowOftenSumsMatchACount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	random := rand.New(rand.NewPCG(1, 2))
	cents := func(v float64) int64 { return int64(math.Round(v * 100)) }
	sums := map[string]map[string]int64{} // by kind and person, in cents
	var events []action
	for kind, amount := range map[string]func() int64{
		"even":       func() int64 { return cents(random.Float64() * 90) },
		"skewed":     func() int64 { return cents(math.Exp(random.NormFloat64()*1.5 + 3)) },
		"refunds":    func() int64 { return cents(random.NormFloat64() * 2000) },
		"one-price":  func() int64 { return 499 },
		"mostly-0":   func() int64 { return max(0, cents(random.NormFloat64()*100-180)) },
		"around-ten": func() int64 { return 996 + int64(random.IntN(4)) + 6*int64(random.IntN(25)/24) },
	} {
		sums[kind] = map[string]int64{}
		for person := range 200 {
			user, times := fmt.Sprintf("user-%d", person), 1
			if kind != "around-ten" {
				times += random.IntN(4)
			}
			for i := range times {
				paid := amount()
				sums[kind][user] += paid
				events = append(events, action{kind: kind, user: user, at: utc(3, 4, 10, i), amount: float64(paid) / 100})
			}
		}
	}
	insertActions(t, ch.Conn, "acme", events...)

	e := insights.NewExecutor(ch.Conn)
	for kind, of := range sums {
		t.Run(kind, func(t *testing.T) {
			resp, err := insights.ExecuteQuery(t.Context(), e, "acme", spentReq(kind), utc(3, 20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			got := resp.GetHowOften()
			sorted := slices.Sorted(maps.Values(of))
			var total int64
			for _, sum := range sorted {
				total += sum
			}
			mean, median := float64(total)/float64(len(of))/100, float64(sorted[99]+sorted[100])/200
			if got.GetPersonCount() != 200 || math.Abs(got.GetMean()-mean) > 1e-6 || math.Abs(got.GetMedian()-median) > 1e-6 {
				t.Errorf("%d people, mean %v, median %v, want 200, %v and %v", got.GetPersonCount(), got.GetMean(), got.GetMedian(), mean, median)
			}
			for _, r := range got.GetRanges() {
				var inside int64
				for _, sum := range sorted {
					// Half a cent less, as the ends are no exact numbers.
					if at := float64(sum) + 0.5; (!r.HasFrom() || at > r.GetFrom()*100) && (!r.HasTo() || at < r.GetTo()*100) {
						inside++
					}
				}
				if r.GetPersonCount() != inside {
					t.Errorf("%v to %v has %d people, want %d", r.GetFrom(), r.GetTo(), r.GetPersonCount(), inside)
				}
			}
			t.Log(insights.DrawnRanges(got.GetRanges()))
		})
	}
}

// ClickHouse should leave out events of other kinds before FINAL merges copies, or the report would take longer.
func TestIntegration_HowOftenFiltersKindsFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	insertActions(t, ch.Conn, "acme", did("buy", "ann", 1)...)
	sql, args, err := insights.HowOftenQuery(howOftenReq("buy"), "acme")
	if err != nil {
		t.Fatal(err)
	}
	plan := explainPlan(t.Context(), t, ch.Conn, "actions = 1", sql, args)
	_, first, _ := strings.Cut(plan, "Prewhere filter column:")
	first, _, _ = strings.Cut(first, "\n")
	if want := "project_id = 'acme' AND kind = 'buy'"; strings.TrimSpace(first) != want {
		t.Errorf("before it merges copies, ClickHouse filters by %q, want %q:\n%s", first, want, plan)
	}
}
