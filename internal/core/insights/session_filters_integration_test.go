package insights_test

import (
	"fmt"
	"maps"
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

const (
	is          = commonv1.FilterOperator_FILTER_OPERATOR_EQUALS
	isNot       = commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS
	contains    = commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS
	notContains = commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS
	isSet       = commonv1.FilterOperator_FILTER_OPERATOR_IS_SET
	isNotSet    = commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET
	in          = commonv1.FilterOperator_FILTER_OPERATOR_IN
	notIn       = commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN
)

// filterBy is a filter on property by values: by one, by a list of them, or by none.
func filterBy(property string, op commonv1.FilterOperator, values ...string) *commonv1.PropertyFilter {
	f := commonv1.PropertyFilter_builder{Property: proto.String(property), Operator: op.Enum()}.Build()
	switch len(values) {
	case 0:
	case 1:
		f.SetValue(values[0])
	default:
		f.SetValues(values)
	}
	return f
}

// every is a group of filters that all have to hold, and either one of which any does.
func every(filters ...*commonv1.PropertyFilter) *insightsv1.FilterGroup {
	return insightsv1.FilterGroup_builder{Filters: filters}.Build()
}

func either(filters ...*commonv1.PropertyFilter) *insightsv1.FilterGroup {
	return insightsv1.FilterGroup_builder{Filters: filters, Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_OR.Enum()}.Build()
}

// chosenBy narrows a request to the sessions that groups choose.
func chosenBy(groups ...*insightsv1.FilterGroup) func(*insightsv1.QueryRequest) {
	return func(req *insightsv1.QueryRequest) { req.GetSpec().SetFilterGroups(groups) }
}

// chosenByAny narrows it to those that any of groups chooses.
func chosenByAny(groups ...*insightsv1.FilterGroup) func(*insightsv1.QueryRequest) {
	return func(req *insightsv1.QueryRequest) {
		req.GetSpec().SetFilterGroups(groups)
		req.GetSpec().SetFilterGroupsOperator(commonv1.LogicalOperator_LOGICAL_OPERATOR_OR)
	}
}

// saw is a session that looked at pages from 10:00 on 3 March 2026, each given by its page view's properties: the second a
// minute after the first, the third four minutes after it, and so on. Each has the session's name in visit.
func saw(name string, pages ...[]string) []action {
	views := make([]action, len(pages))
	for i, props := range pages {
		views[i] = action{
			kind: "page_view", user: name, session: name, at: utc(3, 3, 10, i*i), props: append([]string{"visit", name}, props...),
		}
	}
	return views
}

func page(path string, props ...string) []string {
	return append([]string{"$pathname", path}, props...)
}

// sessionTotals asks for metric of the sessions of 3 March 2026 for each value of property.
func sessionTotals(t *testing.T, e *insights.Executor, project string, metric insightsv1.SessionMetric, property string, change func(*insightsv1.QueryRequest)) map[string]float64 {
	t.Helper()
	req := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Session: insightsv1.SessionQuery_builder{
				Metric: metric.Enum(), Scope: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build(),
			Breakdowns:     splitBy(property),
			BreakdownLimit: proto.Int32(25),
		}.Build(),
		TimeRange:   statsRange(utc(3, 3, 0, 0), utc(3, 4, 0, 0)),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
	change(req)
	resp, err := insights.ExecuteQuery(t.Context(), e, project, req, utc(3, 20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	totals := map[string]float64{}
	for _, s := range resp.GetTrends().GetSeries() {
		for _, p := range s.GetPoints() {
			totals[s.GetBreakdown()[property]] += p.GetValue()
		}
	}
	return totals
}

// listSessions writes each session that change leaves as its name, its page views and its length: "ann: 3 in 4m0s".
func listSessions(t *testing.T, e *insights.Executor, project string, change func(*insightsv1.QueryRequest)) string {
	t.Helper()
	views, seconds := sessionTotals(t, e, project, mEvents, "visit", change), sessionTotals(t, e, project, mDuration, "visit", change)
	var sessions []string
	for _, name := range slices.Sorted(maps.Keys(views)) {
		sessions = append(sessions, fmt.Sprintf("%s: %v in %s", name, views[name], time.Duration(seconds[name])*time.Second))
	}
	return strings.Join(sessions, ", ")
}

// A filter chooses sessions, and each one chosen is measured over all its page views. As on a site that loads each page
// anew, only a session's first page view says where it came from.
func TestIntegration_SessionFilters(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	sessions := map[string][]action{
		"ann": saw("ann", page("/landing", "$referrerDomain", "instagram.com"), page("/pricing", "price", "10"), page("/signup")),
		"bob": saw("bob", page("/landing", "$referrerDomain", "google.com")),
		// Comes back from Google halfway.
		"cat": saw("cat", page("/landing"), page("/pricing", "$referrerDomain", "google.com", "price", "30")),
		"dan": saw("dan", page("/pricing", "$referrerDomain", "google.com", "price", "10"), page("/landing", "price", "30")),
	}
	for _, views := range sessions {
		insertActions(t, ch.Conn, "acme", views...)
	}
	// whole is what listSessions writes for sessions with all their page views.
	whole := func(names string) string {
		var out []string
		for name := range strings.FieldsSeq(names) {
			views := sessions[name]
			out = append(out, fmt.Sprintf("%s: %d in %s", name, len(views), views[len(views)-1].at.Sub(views[0].at)))
		}
		return strings.Join(out, ", ")
	}

	google, pricing, signup := filterBy("$referrerDomain", is, "google.com"), filterBy("$pathname", is, "/pricing"), filterBy("$pathname", is, "/signup")
	number := func(op commonv1.FilterOperator, values ...string) func(*insightsv1.QueryRequest) {
		return chosenBy(every(filterBy("price", op, values...)))
	}
	for _, tc := range []struct {
		name   string
		filter func(*insightsv1.QueryRequest)
		want   string
	}{
		{"no filter", chosenBy(), "ann bob cat dan"},
		{"a page", chosenBy(every(pricing)), "ann cat dan"},
		{"one of two pages", chosenBy(every(filterBy("$pathname", in, "/signup", "/docs"))), "ann"},
		{"a part of a page's path", chosenBy(every(filterBy("$pathname", contains, "sign"))), "ann"},
		{"not a page", chosenBy(every(filterBy("$pathname", isNot, "/pricing"))), "bob"},
		{"neither of two pages", chosenBy(every(filterBy("$pathname", notIn, "/pricing", "/signup"))), "bob"},
		{"no page with a part", chosenBy(every(filterBy("$pathname", notContains, "sign"))), "bob cat dan"},
		{"a property", chosenBy(every(filterBy("price", isSet))), "ann cat dan"},
		{"without a property", chosenBy(every(filterBy("price", isNotSet))), "bob"},

		{"a source", chosenBy(every(google)), "bob dan"},
		{"another source", chosenBy(every(filterBy("$referrerDomain", isNot, "google.com"))), "ann cat"},
		{"any source", chosenBy(every(filterBy("$referrerDomain", isSet))), "ann bob dan"},
		{"no source", chosenBy(every(filterBy("$referrerDomain", isNotSet))), "cat"},

		// One number that passes is enough for each of them, and bob has none.
		{"less than", number(commonv1.FilterOperator_FILTER_OPERATOR_LT, "20"), "ann dan"},
		{"at most", number(commonv1.FilterOperator_FILTER_OPERATOR_LTE, "10"), "ann dan"},
		{"more than", number(commonv1.FilterOperator_FILTER_OPERATOR_GT, "20"), "cat dan"},
		{"at least", number(commonv1.FilterOperator_FILTER_OPERATOR_GTE, "10"), "ann cat dan"},
		{"between", number(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN, "5", "15"), "ann dan"},
		{"not between", number(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN, "5", "15"), "cat dan"},

		{"two pages", chosenBy(every(pricing, signup)), "ann"},
		{"a page and not another", chosenBy(every(pricing, filterBy("$pathname", isNot, "/signup"))), "cat dan"},
		{"a source and a page", chosenBy(every(google, pricing)), "dan"},
		{"a source or a page", chosenBy(either(google, signup)), "ann bob dan"},
		{"a page, and a source or another page", chosenBy(every(pricing), either(google, signup)), "ann dan"},
		{"a source and a page, or another page", chosenByAny(every(google, pricing), every(signup)), "ann dan"},
		{"a page that nobody saw", chosenBy(every(filterBy("$pathname", is, "/docs"))), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := listSessions(t, e, "acme", tc.filter), whole(tc.want); got != want {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}

	// Each session is on one side of a filter and its opposite.
	for property, value := range map[string]string{"$pathname": "/pricing", "$referrerDomain": "google.com", "price": "10"} {
		for _, c := range []struct {
			op, opposite commonv1.FilterOperator
			values       []string
		}{
			{is, isNot, []string{value}}, {contains, notContains, []string{value}}, {in, notIn, []string{value, "other"}}, {isSet, isNotSet, nil},
		} {
			count := func(op commonv1.FilterOperator) int {
				return len(sessionTotals(t, e, "acme", mSessions, "visit", chosenBy(every(filterBy(property, op, c.values...)))))
			}
			if yes, no := count(c.op), count(c.opposite); yes+no != len(sessions) {
				t.Errorf("%s: %v sessions with %s and %v with %s, want %v together", property, yes, c.op, no, c.opposite, len(sessions))
			}
		}
	}

	t.Run("every answer", func(t *testing.T) {
		day := utc(3, 3, 0, 0)
		// One read for both periods, and one for each.
		for _, prior := range []time.Time{day.AddDate(0, 0, -1), day.AddDate(0, 0, -20)} {
			req := sessionStatsQuery(stripMetrics, day, day.AddDate(0, 0, 1), prior, prior.AddDate(0, 0, 1), insightsv1.Granularity_GRANULARITY_HOUR)
			chosenBy(every(filterBy("$pathname", is, "/landing")))(req)
			window, _ := runSessionStats(t, t.Context(), e, "acme", req)
			requireTotals(t, "window", window, statsTotals{mSessions: 4, mEvents: 2, mBounce: 25, mDuration: (240 + 0 + 60 + 60) / 4.0})
		}
	})
}

// After a click on a row of Sources, the tile Sessions shows the number in that row, for each property that says where a
// session came from. Any other property takes a session by any of its page views.
func TestIntegration_SessionsOfASource(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	sources := []string{"$referrer", "$referrerDomain", "$channel", "$utmSource", "$utmMedium", "$utmCampaign", "$utmTerm", "$utmContent"}
	from := func(value string) []string {
		var props []string
		for _, property := range append(sources, "$browser") {
			props = append(props, property, value)
		}
		return props
	}
	for _, views := range [][]action{
		saw("ann", from("101"), from("202")),
		saw("bob", from("202")),
		saw("cat", nil, from("202")),
		saw("dan", from("101"), nil),
	} {
		insertActions(t, ch.Conn, "acme", views...)
	}

	const above = commonv1.FilterOperator_FILTER_OPERATOR_GT
	for _, property := range sources {
		list := sessionTotals(t, e, "acme", insightsv1.SessionMetric_SESSION_METRIC_ENTRY, property, chosenBy())
		if want := map[string]float64{"101": 2, "202": 1, "": 1}; !maps.Equal(list, want) {
			t.Fatalf("the list of %s is %v, want %v", property, list, want)
		}
		for value, want := range list {
			filter := filterBy(property, is, value)
			if value == "" {
				filter = filterBy(property, isNotSet)
			}
			got := 0.0
			for _, n := range sessionTotals(t, e, "acme", mSessions, property, chosenBy(every(filter))) {
				got += n
			}
			if got != want {
				t.Errorf("%s = %q: %v sessions, and %v in the list", property, value, got, want)
			}
		}
		// Not cat, whose first page view has no number.
		if got, want := listSessions(t, e, "acme", chosenBy(every(filterBy(property, above, "150")))), "bob: 1 in 0s"; got != want {
			t.Errorf("%s above 150: got %q, want %q", property, got, want)
		}
	}
	if got, want := listSessions(t, e, "acme", chosenBy(every(filterBy("$browser", is, "202")))), "ann: 2 in 1m0s, bob: 1 in 0s, cat: 2 in 1m0s"; got != want {
		t.Errorf("$browser: got %q, want %q", got, want)
	}
}

// A filter on a site leaves out the page views on other sites, so that each has its own numbers.
func TestIntegration_SessionsOfASite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	docs, shop := []string{"$hostname", "docs.example.com"}, []string{"$hostname", "shop.example.com"}
	insertActions(t, ch.Conn, "acme", slices.Concat(
		saw("ann", page("/start", append(docs, "$referrerDomain", "google.com")...), page("/pricing", shop...), page("/api", docs...)),
		saw("bob", page("/pricing", shop...), page("/cart", shop...)),
		saw("cat", page("/start", docs...)),
		saw("dan", page("/cart", shop...)),
	)...)

	onDocs, notOnDocs := filterBy("$hostname", is, "docs.example.com"), filterBy("$hostname", isNot, "docs.example.com")
	api, pricing := filterBy("$pathname", is, "/api"), filterBy("$pathname", is, "/pricing")
	for _, tc := range []struct {
		name   string
		filter func(*insightsv1.QueryRequest)
		want   string
	}{
		{"a site", chosenBy(every(onDocs)), "ann: 2 in 4m0s, cat: 1 in 0s"},
		{"not a site", chosenBy(every(notOnDocs)), "ann: 1 in 0s, bob: 2 in 1m0s, dan: 1 in 0s"},
		{"a site and a page on it", chosenBy(every(onDocs, api)), "ann: 2 in 4m0s"},
		{"a site and a page elsewhere", chosenBy(every(onDocs, pricing)), ""},
		{"a site and a source", chosenBy(every(onDocs), every(filterBy("$referrerDomain", is, "google.com"))), "ann: 2 in 4m0s"},
		// Of its page views on that site, the first has no source.
		{"another site and no source", chosenBy(every(notOnDocs, filterBy("$referrerDomain", isNotSet))), "ann: 1 in 0s, bob: 2 in 1m0s, dan: 1 in 0s"},
		{"one of two sites", chosenBy(either(onDocs, filterBy("$hostname", is, "shop.example.com"))), "ann: 3 in 4m0s, bob: 2 in 1m0s, cat: 1 in 0s, dan: 1 in 0s"},
		{"a site or a page", chosenBy(either(onDocs, pricing)), "ann: 3 in 4m0s, bob: 2 in 1m0s, cat: 1 in 0s"},
		// How a dashboard's filter on the site joins a chart's own "or".
		{"a site and one of two pages", chosenByAny(every(api, onDocs), every(pricing, onDocs)), "ann: 2 in 4m0s"},
		{"a site, or a page", chosenByAny(every(onDocs), every(pricing)), "ann: 3 in 4m0s, bob: 2 in 1m0s, cat: 1 in 0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listSessions(t, e, "acme", tc.filter); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// A filter by a property of people takes a session with any page view by somebody it holds for, or without any by somebody
// it is meant to leave out.
func TestIntegration_SessionsOfPeople(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	for _, p := range [][2]string{{"ann", "pro"}, {"bob", "free"}, {"dan", "pro"}} {
		if err := ch.Conn.Exec(t.Context(), `INSERT INTO profiles (id, project_id, external_id, properties, create_time, update_time, insert_time)
			VALUES (?, 'acme', ?, ?, now64(3), now64(3), now64(3))`, "p-"+p[0], p[0], `{"plan":"`+p[1]+`","$channel":"Email","$hostname":"example.com"}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := ch.Conn.Exec(t.Context(), "INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES ('anon-ann', 'p-ann', 'ann', 'acme')"); err != nil {
		t.Fatal(err)
	}
	// ann signs in on the second page, on a device that pug knows as hers, and dan on one that it doesn't.
	ann, dan := saw("ann", page("/landing"), page("/account")), saw("dan", page("/landing"), page("/account"))
	ann[0].user, dan[0].user = "anon-ann", "anon-somebody"
	insertActions(t, ch.Conn, "acme", slices.Concat(ann, saw("bob", page("/account")), saw("cat", page("/landing"), page("/pricing")), dan)...)

	person := func(property string, op commonv1.FilterOperator, values ...string) *commonv1.PropertyFilter {
		f := filterBy(property, op, values...)
		f.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)
		return f
	}
	for _, tc := range []struct {
		name   string
		filter func(*insightsv1.QueryRequest)
		want   string
	}{
		{"somebody on pro", chosenBy(every(person("plan", is, "pro"))), "ann: 2 in 1m0s, dan: 2 in 1m0s"},
		{"nobody on pro", chosenBy(every(person("plan", isNot, "pro"))), "bob: 1 in 0s, cat: 2 in 1m0s"},
		{"nobody with a plan", chosenBy(every(person("plan", isNotSet))), "cat: 2 in 1m0s"},
		{"somebody on pro, or a page", chosenBy(either(person("plan", is, "pro"), filterBy("$pathname", is, "/pricing"))), "ann: 2 in 1m0s, cat: 2 in 1m0s, dan: 2 in 1m0s"},
		// Whatever its name, it is neither where the session came from nor the site it was on.
		{"somebody with a channel", chosenBy(every(person("$channel", is, "Email"))), "ann: 2 in 1m0s, bob: 1 in 0s, dan: 2 in 1m0s"},
		{"somebody with a site", chosenBy(every(person("$hostname", is, "example.com"))), "ann: 2 in 1m0s, bob: 1 in 0s, dan: 2 in 1m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listSessions(t, e, "acme", tc.filter); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// What a session is stays the same: it belongs to the day it began on, a bot's page view makes it a bot's, and the scope
// says which of its events count.
func TestIntegration_SessionFiltersKeepTheRest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	late := saw("ann", page("/landing"), page("/pricing"))
	late[0].at, late[1].at = utc(3, 3, 23, 50), utc(3, 4, 0, 10)
	scoped := saw("cat", page("/landing"), page("/pricing"), page("/docs/start"), page("/docs/api"))
	scoped[1].kind = "click"
	insertActions(t, ch.Conn, "night", late...)
	insertActions(t, ch.Conn, "bots", saw("bob", page("/landing", "$bot", "true"), page("/pricing"))...)
	insertActions(t, ch.Conn, "scoped", scoped...)

	sawPricing := chosenBy(every(filterBy("$pathname", is, "/pricing")))
	ofDocs := func(path string) func(*insightsv1.QueryRequest) {
		return func(req *insightsv1.QueryRequest) {
			chosenBy(every(filterBy("$pathname", is, path)))(req)
			req.GetSpec().GetSession().GetScope().SetFilters([]*commonv1.PropertyFilter{filterBy("$pathname", contains, "/docs")})
		}
	}
	for _, tc := range []struct {
		name, project string
		change        func(*insightsv1.QueryRequest)
		want          string
	}{
		{"on the day it began", "night", sawPricing, "ann: 2 in 20m0s"},
		{"on the day it saw the page", "night", func(req *insightsv1.QueryRequest) {
			sawPricing(req)
			req.SetTimeRange(statsRange(utc(3, 4, 0, 0), utc(3, 5, 0, 0)))
		}, ""},
		{"a bot on another page", "bots", sawPricing, ""},
		{"with bots", "bots", func(req *insightsv1.QueryRequest) {
			sawPricing(req)
			req.GetSpec().SetIncludeBots(true)
		}, "bob: 2 in 1m0s"},
		{"by an event outside the scope", "scoped", sawPricing, ""},
		{"by a page in the scope", "scoped", ofDocs("/docs/api"), "cat: 2 in 5m0s"},
		{"by a page that the scope leaves out", "scoped", ofDocs("/landing"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listSessions(t, e, tc.project, tc.change); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
