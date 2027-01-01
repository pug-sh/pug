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

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// nestedReq asks for what kind's amounts add up to from 2 to 16 March 2026, by each of properties within the one
// before it.
func nestedReq(kind string, limit int32, properties ...string) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:               commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
				Aggregation:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
				AggregationProperty: proto.String("amount"),
			}.Build()},
			Breakdowns:     splitBy(properties...),
			BreakdownLimit: proto.Int32(limit),
			NestBreakdowns: proto.Bool(true),
		}.Build(),
		TimeRange:   statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

// counted has req count events instead.
func counted(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	req.GetSpec().GetEvents()[0].ClearAggregation()
	req.GetSpec().GetEvents()[0].ClearAggregationProperty()
	return req
}

// visits has req count sessions instead.
func visits(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	req.GetSpec().SetEvents(nil)
	req.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build())
	return req
}

// nestedTotals asks req and writes each row of the answer as text: "a > b: 5" for the value b of the second breakdown
// within a of the first, and "a > (others): 5" for the rest of a.
func nestedTotals(t *testing.T, e *insights.Executor, req *insightsv1.QueryRequest) []string {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, "acme", req, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.HasTrends() || len(resp.GetTrends().GetSeries()) > 0 {
		t.Fatalf("want a trends answer without series, got %v", resp)
	}
	var rows []string
	for _, r := range resp.GetTrends().GetNestedTotals() {
		values := r.GetBreakdownValues()
		if r.GetIsOthers() {
			if last := values[len(values)-1]; last != "$others" {
				t.Errorf("the last value of %v is %q, want $others", values, last)
			}
			values[len(values)-1] = "(others)"
		}
		rows = append(rows, nestedRow(values, r.GetTotal()))
	}
	return rows
}

func nestedRow(values []string, total float64) string {
	name := "all"
	if len(values) > 0 {
		name = strings.Join(values, " > ")
	}
	return fmt.Sprintf("%s: %v", name, total)
}

func checkRows(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestIntegration_NestedTotals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))

	at := utc(3, 4, 10, 0)
	paid := func(kind string, amount any, props ...string) action {
		return action{kind: kind, user: "ann", at: at, amount: amount, props: props}
	}
	from := func(channel, campaign string) []string {
		return []string{"$channel", channel, "$utmCampaign", campaign}
	}
	events := []action{
		paid("purchase", 250.0, from("Paid Search", "spring")...),
		paid("purchase", 150.0, from("Paid Search", "spring")...),
		paid("purchase", 150.0, from("Paid Search", "brand")...),
		paid("purchase", 30.0, from("Paid Search", "summer")...),
		paid("purchase", 20.0, from("Paid Search", "winter")...),
		paid("purchase", 300.0, "$channel", "Direct"),
		paid("purchase", 60.0, from("Email", "digest")...),
		paid("purchase", 40.0, from("Referral", "partner")...),

		paid("refund", 100.0, "plan", "pro", "size", "s"),
		paid("refund", -20.0, "plan", "pro", "size", "l"),
		paid("refund", -45.5, "plan", "team", "size", "s"),
		paid("refund", 5.0, "plan", "team", "size", "l"),
		paid("refund", 0.0, "plan", "free", "size", "s"),

		// A sale of nothing anybody can add up, and one no number can hold.
		paid("sale", 9.5, "plan", "pro", "size", "s"),
		paid("sale", "0.5", "plan", "pro", "size", "s"),
		paid("sale", "a lot", "plan", "pro", "size", "l"),
		paid("sale", nil, "plan", "team", "size", "s"),
		paid("sale", "nan", "plan", "team", "size", "s"),
		paid("sale", "inf", "plan", "team", "size", "l"),
		paid("fraud", 1.7e308, "plan", "pro", "size", "s"),
		paid("fraud", 1.7e308, "plan", "pro", "size", "s"),
		paid("fraud", -1.7e308, "plan", "pro", "size", "l"),
		paid("fraud", -1.7e308, "plan", "pro", "size", "l"),
		paid("fraud", 3.0, "plan", "team", "size", "l"),

		// Somebody can name a value like the rest of them.
		paid("odd", 9.0, "plan", "$others", "size", "$others"),
		paid("odd", 5.0, "plan", "$others", "size", ""),
		paid("odd", 4.0, "size", "s"),
		paid("odd", 2.0, "plan", "pro"),
		paid("odd", 1.0, "plan", "team"),

		// Values of one total come in the order of their names, as a chart's series do.
		paid("tie", 5.0, "plan", "c", "size", "z"),
		paid("tie", 5.0, "plan", "a", "size", "y"),
		paid("tie", 5.0, "plan", "b", "size", "x"),
		paid("tie", 5.0, "plan", "d", "size", "2"),
		paid("tie", 5.0, "plan", "d", "size", "1"),
	}
	// Nine channels, of which the last five are under 2% together.
	for i, amount := range []float64{500, 250, 150, 85, 6, 4, 3, 1, 1} {
		events = append(events, paid("order", amount, from(fmt.Sprintf("channel %d", i+1), "only")...))
	}
	// 23 plans, the later the larger, and each in one size and one color.
	for i := range 23 {
		events = append(events, paid("visit", float64(i+1), "plan", fmt.Sprintf("plan-%02d", i+1), "size", "s", "color", "red", "shape", "round", "age", "new"))
	}
	insertActions(t, ch.Conn, "acme", events...)
	insertActions(t, ch.Conn, "other", paid("purchase", 7.0, from("Email", "digest")...))

	for _, tc := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want []string
	}{
		{"each value's parts, and the rest of each", nestedReq("purchase", 2, "$channel", "$utmCampaign"), []string{
			"all: 1000",
			"Paid Search: 600",
			"Paid Search > spring: 400",
			"Paid Search > brand: 150",
			"Paid Search > (others): 50",
			"Direct: 300",
			"Direct > : 300",
			"(others): 100",
		}},
		{"the other way around", nestedReq("purchase", 1, "$utmCampaign", "$channel"), []string{
			"all: 1000",
			"spring: 400",
			"spring > Paid Search: 400",
			"(others): 600",
		}},
		{"how many events", counted(nestedReq("purchase", 1, "$channel", "$utmCampaign")), []string{
			"all: 8",
			"Paid Search: 5",
			"Paid Search > spring: 2",
			"Paid Search > (others): 3",
			"(others): 3",
		}},
		{"small first values", nestedReq("order", 25, "$channel", "$utmCampaign"), []string{
			"all: 1000",
			"channel 1: 500", "channel 1 > only: 500",
			"channel 2: 250", "channel 2 > only: 250",
			"channel 3: 150", "channel 3 > only: 150",
			"channel 4: 85", "channel 4 > only: 85",
			"channel 5: 6", "channel 5 > only: 6",
			"channel 6: 4", "channel 6 > only: 4",
			"channel 7: 3", "channel 7 > only: 3",
			"channel 8: 1", "channel 8 > only: 1",
			"channel 9: 1", "channel 9 > only: 1",
		}},
		{"refunds", nestedReq("refund", 25, "plan", "size"), []string{
			"all: 39.5",
			"pro: 80", "pro > s: 100", "pro > l: -20",
			"free: 0", "free > s: 0",
			"team: -40.5", "team > l: 5", "team > s: -45.5",
		}},
		{"refunds in the rest", nestedReq("refund", 1, "plan", "size"), []string{
			"all: 39.5",
			"pro: 80", "pro > s: 100", "pro > (others): -20",
			"(others): -40.5",
		}},
		{"what is no number", nestedReq("sale", 25, "plan", "size"), []string{"all: 10", "pro: 10", "pro > s: 10"}},
		{"more than a number can be", nestedReq("fraud", 25, "plan", "size"), []string{
			"all: 0",
			"team: 3", "team > l: 3",
			"pro: 0", "pro > s: 0", "pro > l: 0",
		}},
		{"a value called $others", nestedReq("odd", 2, "plan", "size"), []string{
			"all: 21",
			"$others: 14", "$others > $others: 9", "$others > : 5",
			": 4", " > s: 4",
			"(others): 3",
		}},
		{"values of one total", nestedReq("tie", 3, "plan", "size"), []string{
			"all: 25",
			"d: 10", "d > 1: 5", "d > 2: 5",
			"a: 5", "a > y: 5",
			"b: 5", "b > x: 5",
			"(others): 5",
		}},
		{"nothing", nestedReq("read", 25, "plan", "size"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRows(t, nestedTotals(t, e, tc.req), tc.want)
		})
	}

	// However high the limit, the answer stays readable: at most 10,000 values of the last breakdown.
	for _, tc := range []struct {
		limit      int32
		properties []string
		want       int
	}{
		{0, []string{"plan", "size"}, 10},
		{100, []string{"plan", "size"}, 23},
		{20, []string{"plan", "size", "color"}, 20},
		{25, []string{"plan", "size", "color"}, 21},
		{25, []string{"plan", "size", "color", "shape"}, 10},
		{0, []string{"plan", "size", "color", "shape", "age"}, 6},
		{25, []string{"plan", "size", "color", "shape", "age"}, 6},
	} {
		t.Run(fmt.Sprintf("a limit of %d with %d breakdowns", tc.limit, len(tc.properties)), func(t *testing.T) {
			var plans, rest int
			for _, row := range nestedTotals(t, e, nestedReq("visit", tc.limit, tc.properties...)) {
				switch {
				case strings.HasPrefix(row, "(others)"):
					rest++
				case strings.HasPrefix(row, "plan-") && !strings.Contains(row, " > "):
					plans++
				}
			}
			wantRest := 1
			if tc.want == 23 {
				wantRest = 0
			}
			if plans != tc.want || rest != wantRest {
				t.Errorf("%d plans and %d rows of the rest, want %d and %d", plans, rest, tc.want, wantRest)
			}
		})
	}
}

// Nested totals count the events that a chart's lines do.
func TestIntegration_NestedTotalsCountWhatTheLinesDo(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	bought := func(kind, user string, at time.Time, amount float64, props ...string) action {
		return action{kind: kind, user: user, at: at, amount: amount, props: append(props, "plan", "pro", "size", "s")}
	}
	noon := utc(3, 4, 12, 0)
	insertActions(t, ch.Conn, "acme",
		bought("buy", "ann", noon, 1),
		bought("buy", "cookieless-1", noon, 2),
		bought("buy", "bot", noon, 4, "$bot", "true"),
		bought("buy", "bob", noon, 8, "$country", "DE"),
		bought("buy", "cat", noon, 16, "via", "email"),
		bought("rent", "ann", noon, 32),
		// The range holds its first instant and not its last.
		bought("buy", "ann", utc(3, 2, 0, 0), 64),
		bought("buy", "ann", utc(3, 16, 0, 0).Add(-time.Millisecond), 128),
		bought("buy", "ann", utc(3, 2, 0, 0).Add(-time.Millisecond), 256),
		bought("buy", "ann", utc(3, 16, 0, 0), 512),
	)
	insertActions(t, ch.Conn, "other", bought("buy", "ann", noon, 1024))

	set := func(change func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
		req := nestedReq("buy", 25, "plan", "size")
		change(req.GetSpec())
		return req
	}
	for _, tc := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want float64
	}{
		{"cookieless visitors, but no bots", set(func(*insightsv1.InsightQuerySpec) {}), 1 + 2 + 8 + 16 + 64 + 128},
		{"bots", set(func(s *insightsv1.InsightQuerySpec) { s.SetIncludeBots(true) }), 1 + 2 + 4 + 8 + 16 + 64 + 128},
		{"every kind", set(func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].GetEvent().ClearKind()
			s.GetEvents()[0].SetCombineKinds(true)
		}), 1 + 2 + 8 + 16 + 32 + 64 + 128},
		{"every kind, with no filter in place of an empty one", set(func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].ClearEvent()
			s.GetEvents()[0].SetCombineKinds(true)
		}), 1 + 2 + 8 + 16 + 32 + 64 + 128},
		{"the event's filter", set(func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("via", "email")})
		}), 16},
		{"the chart's filter", set(func(s *insightsv1.InsightQuerySpec) {
			s.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{equals("$country", "DE")}}.Build()})
		}), 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := []string{nestedRow(nil, tc.want), nestedRow([]string{"pro"}, tc.want), nestedRow([]string{"pro", "s"}, tc.want)}
			checkRows(t, nestedTotals(t, e, tc.req), want)
			checkLines(t, e, tc.req, tc.want)
		})
	}
}

// checkLines checks what the points of the lines that req gives without nest_breakdowns add up to.
func checkLines(t *testing.T, e *insights.Executor, req *insightsv1.QueryRequest, want float64) {
	t.Helper()
	lines := proto.CloneOf(req)
	lines.GetSpec().SetNestBreakdowns(false)
	resp, err := insights.ExecuteQuery(t.Context(), e, "acme", lines, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var points float64
	for _, s := range resp.GetTrends().GetSeries() {
		for _, p := range s.GetPoints() {
			points += p.GetValue()
		}
	}
	if points != want {
		t.Errorf("the points of the lines add up to %v, want %v", points, want)
	}
}

// A session counts once, with the values of its first event, as it does for a chart's lines.
func TestIntegration_NestedTotalsOfSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	noon, from, to := utc(3, 4, 12, 0), utc(3, 2, 0, 0), utc(3, 16, 0, 0)
	spring, brand := []string{"$channel", "Paid Search", "$utmCampaign", "spring"}, []string{"$channel", "Paid Search", "$utmCampaign", "brand"}
	digest, partner := []string{"$channel", "Email", "$utmCampaign", "digest"}, []string{"$channel", "Referral", "$utmCampaign", "partner"}
	direct := []string{"$channel", "Direct"}
	page := func(session string, at time.Time, props ...string) action {
		return action{session: session, kind: "page_view", user: "ann", at: at, props: props}
	}
	insertActions(t, ch.Conn, "acme",
		page("looked", noon, spring...),
		page("looked", noon.Add(time.Minute), spring...),
		page("bought", noon, spring...),
		page("bought", noon.Add(time.Minute), direct...),
		action{session: "bought", kind: "purchase", user: "ann", at: noon.Add(2 * time.Minute), props: direct},
		page("two ads", noon, brand...),
		page("two ads", noon.Add(time.Minute), digest...),
		page("an ad later", noon, direct...),
		page("an ad later", noon.Add(time.Minute), spring...),
		action{session: "no consent", kind: "page_view", user: "cookieless-1", at: noon, props: digest},
		// Each counts in the range that holds its start.
		page("before", from.Add(-time.Minute), digest...),
		page("before", from.Add(time.Minute), digest...),
		page("at the end", to.Add(-time.Minute), partner...),
		page("at the end", to.Add(time.Minute), digest...),
		// One tagged event makes all of it a bot's.
		page("bot", noon, digest...),
		page("bot", noon.Add(time.Minute), "$channel", "Email", "$bot", "true"),
	)
	insertActions(t, ch.Conn, "other", page("bought", noon.Add(-time.Minute), digest...))

	of := func(limit int32, change func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
		req := visits(nestedReq("", limit, "$channel", "$utmCampaign"))
		change(req.GetSpec())
		return req
	}
	scope := func(kind string) func(*insightsv1.InsightQuerySpec) {
		return func(s *insightsv1.InsightQuerySpec) {
			s.GetSession().SetScope(commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build())
		}
	}
	for _, tc := range []struct {
		name  string
		req   *insightsv1.QueryRequest
		want  []string
		total float64
	}{
		{"by where each came from", of(25, func(*insightsv1.InsightQuerySpec) {}), []string{
			"all: 6",
			"Paid Search: 3", "Paid Search > spring: 2", "Paid Search > brand: 1",
			"Direct: 1", "Direct > : 1",
			"Email: 1", "Email > digest: 1",
			"Referral: 1", "Referral > partner: 1",
		}, 6},
		{"the rest of each", of(1, func(*insightsv1.InsightQuerySpec) {}), []string{
			"all: 6",
			"Paid Search: 3", "Paid Search > spring: 2", "Paid Search > (others): 1",
			"(others): 3",
		}, 6},
		{"with bots", of(1, func(s *insightsv1.InsightQuerySpec) { s.SetIncludeBots(true) }), []string{
			"all: 7",
			"Paid Search: 3", "Paid Search > spring: 2", "Paid Search > (others): 1",
			"(others): 4",
		}, 7},
		// Only the scope's events count, and the first of them has the values.
		{"with a purchase", of(25, scope("purchase")), []string{"all: 1", "Direct: 1", "Direct > : 1"}, 1},
		{"with nothing of the kind", of(25, scope("read")), nil, 0},
		// It takes the sessions that the campaign began, and not one that came back through its ad later.
		{"the chart's filter", of(25, func(s *insightsv1.InsightQuerySpec) {
			s.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{equals("$utmCampaign", "spring")}}.Build()})
		}), []string{"all: 2", "Paid Search: 2", "Paid Search > spring: 2"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRows(t, nestedTotals(t, e, tc.req), tc.want)
			checkLines(t, e, tc.req, tc.total)
		})
	}
}

// split is a value's total, and its parts by the next breakdown.
type split struct {
	total float64
	parts map[string]*split
}

// add adds amount to s, and to its part by the event's value of each property.
func (s *split) add(event action, amount float64, properties []string) {
	values := map[string]string{}
	for pair := range slices.Chunk(event.props, 2) {
		values[pair[0]] = pair[1]
	}
	s.total += amount
	for _, p := range properties {
		if s.parts == nil {
			s.parts = map[string]*split{}
		}
		if s.parts[values[p]] == nil {
			s.parts[values[p]] = &split{}
		}
		s = s.parts[values[p]]
		s.total += amount
	}
}

// rows are the rows of s, whose value is the last of values: its largest parts, up to limit, and the rest of them.
func (s *split) rows(values []string, limit int) []string {
	rows := []string{nestedRow(values, s.total)}
	names := slices.SortedFunc(maps.Keys(s.parts), func(a, b string) int {
		return cmp.Or(cmp.Compare(s.parts[b].total, s.parts[a].total), cmp.Compare(a, b))
	})
	var rest float64
	for i, name := range names {
		if i < limit {
			rows = append(rows, s.parts[name].rows(append(slices.Clone(values), name), limit)...)
		} else {
			rest += s.parts[name].total
		}
	}
	if len(names) > limit {
		rows = append(rows, nestedRow(append(slices.Clone(values), "(others)"), rest))
	}
	return rows
}

// Every row is the one that adding up the events by hand gives, however deep the split.
func TestIntegration_NestedTotalsMatchACount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	random := rand.New(rand.NewPCG(1, 2))
	properties := []string{"$channel", "plan", "$country", "size", "color"}
	different := []int{9, 7, 4, 30, 3} // how many values each has
	var events []action
	first := map[string]action{} // of each session
	for _, second := range random.Perm(4000) {
		// Whole numbers add up to the same in any order, and small ones often to the same total.
		event := action{kind: "buy", user: "ann", at: utc(3, 4, 10, 0).Add(time.Duration(second) * time.Second), amount: float64(random.IntN(12) - 2)}
		event.session = strconv.Itoa(random.IntN(900))
		for i, p := range properties {
			if v := random.IntN(random.IntN(different[i]) + 1); v > 0 {
				event.props = append(event.props, p, fmt.Sprintf("%s-%d", strings.TrimPrefix(p, "$"), v))
			}
		}
		events = append(events, event)
		if f, ok := first[event.session]; !ok || event.at.Before(f.at) {
			first[event.session] = event
		}
	}
	insertActions(t, ch.Conn, "acme", events...)

	for _, tc := range []struct{ breakdowns, limit int }{{2, 1}, {2, 3}, {2, 100}, {3, 2}, {3, 21}, {4, 3}, {4, 10}, {5, 2}, {5, 6}} {
		t.Run(fmt.Sprintf("%d breakdowns, %d of each", tc.breakdowns, tc.limit), func(t *testing.T) {
			by := properties[:tc.breakdowns]
			sums, counts, sessions := &split{}, &split{}, &split{}
			for _, event := range events {
				sums.add(event, event.amount.(float64), by)
				counts.add(event, 1, by)
			}
			for _, event := range first {
				sessions.add(event, 1, by)
			}
			req := nestedReq("buy", int32(tc.limit), by...)
			checkRows(t, nestedTotals(t, e, req), sums.rows(nil, tc.limit))
			checkRows(t, nestedTotals(t, e, counted(req)), counts.rows(nil, tc.limit))
			checkRows(t, nestedTotals(t, e, visits(req)), sessions.rows(nil, tc.limit))
		})
	}
}
