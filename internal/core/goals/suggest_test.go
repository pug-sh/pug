package goals

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// doing gives a project so many visitors who land on its home page and do one thing a minute later: an event of the kind, on
// the page path, with the text unless it is "".
func doing(project string, visitors int, kind, path, text string) []testutil.Event {
	var events []testutil.Event
	for i := range visitors {
		visitor := fmt.Sprintf("%s%s%s-%d", kind, path, text, i)
		arrived := at(10, 9, i)
		var custom map[string]string
		if text != "" {
			custom = map[string]string{"text": text}
		}
		events = append(events, act(project, visitor, "page_view", arrived, "/", nil),
			act(project, visitor, kind, arrived.Add(time.Minute), path, custom))
	}
	return events
}

func TestSuggest(t *testing.T) {
	s := newStore(t)
	ch := newClickHouse(t)
	s.ch = insights.NewExecutor(ch)
	var events []testutil.Event
	for _, d := range []struct {
		visitors   int
		kind, path string
		text       string
	}{
		{visitors: 9, kind: "page_view", path: "/blog"},
		{visitors: 6, kind: "click", text: "Start free"},
		{visitors: 6, kind: "click", text: "A paragraph, which is far too long for a button"},
		{visitors: 3, kind: "page_view", path: "/thank-you"},
		{visitors: 2, kind: "page_view", path: "/thank-you/"},
		{visitors: 4, kind: "page_view", path: "/contact"},
		{visitors: 6, kind: "page_view", path: "/not-utf8-\xff"},
		{visitors: 6, kind: "page_view", path: "/offer//"}, // the goal's filter would match "/offer" and "/offer/"
		{visitors: 6, kind: "click", text: "\u00a0"},       // nothing to name it by, nor the next
		{visitors: 6, kind: "__"},
		{visitors: 7, kind: "scroll"},
		{visitors: 10, kind: "page-viewed"}, // a site sends this one and the next by itself
		{visitors: 10, kind: "story_heartbeat"},
		{visitors: 6, kind: "rage_click", text: "Start now"},
		{visitors: 8, kind: "trial_started"},
		{visitors: 5, kind: "tour_booked"},
	} {
		events = append(events, doing(s.project, d.visitors, d.kind, d.path, d.text)...)
	}
	testutil.InsertEvents(t.Context(), t, ch, events...)

	n := func(visitors int64) Counts { return Counts{Visitors: visitors, AfterArriving: visitors} }
	page := func(paths ...string) *commonv1.EventFilter {
		event := visited(paths...)
		event.GetFilters()[0].SetSource(commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
		return event
	}
	blog := Suggestion{DisplayName: "/blog", Event: page("/blog", "/blog/"), Counts: n(9)}
	want := []Suggestion{
		{DisplayName: "Trial started", Event: commonv1.EventFilter_builder{Kind: proto.String("trial_started")}.Build(), Counts: n(8), LooksLikeGoal: true},
		{DisplayName: "Start free", Event: commonv1.EventFilter_builder{
			Kind: proto.String("click"),
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("text"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("Start free"),
				Source:   commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
			}.Build()},
		}.Build(), Counts: n(6), LooksLikeGoal: true},
		{DisplayName: "/thank-you", Event: page("/thank-you", "/thank-you/"), Counts: n(5), LooksLikeGoal: true},
		{DisplayName: "Tour booked", Event: commonv1.EventFilter_builder{Kind: proto.String("tour_booked")}.Build(), Counts: n(5), LooksLikeGoal: true},
		blog,
	}
	check := func(when string, want []Suggestion) {
		t.Helper()
		got, err := s.Suggest(t.Context(), s.project, at(20, 12, 0))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got, want, func(a, b Suggestion) bool {
			return a.DisplayName == b.DisplayName && a.Counts == b.Counts && a.LooksLikeGoal == b.LooksLikeGoal && proto.Equal(a.Event, b.Event)
		}) {
			t.Errorf("%s: suggestions = %+v, want %+v", when, got, want)
		}
	}
	check("with no goals", want)

	// What a suggestion counts is what the goal made of it counts.
	counts, err := s.Count(t.Context(), s.project, []*commonv1.EventFilter{want[0].Event, want[1].Event, want[2].Event, blog.Event}, at(20, 12, 0))
	if err != nil || !slices.Equal(counts, []Counts{n(8), n(6), n(5), n(9)}) {
		t.Errorf("counts of the suggested events = %+v, %v, want the suggestions' own", counts, err)
	}

	// An assistant may set the goal without the source that the suggestion names, or with its paths the other way round, and
	// the app may send an empty value.
	empty := page("/blog", "/blog/")
	empty.GetFilters()[0].SetValue("")
	for _, set := range []struct {
		how   string
		event *commonv1.EventFilter
	}{{"as suggested", blog.Event}, {"without a source", visited("/blog", "/blog/")}, {"the other way round", page("/blog/", "/blog")}, {"with an empty value", empty}} {
		g := s.create(t, "Blog", set.event)
		check("with a goal on the blog, set "+set.how, want[:4])
		if err := s.Delete(t.Context(), s.project, g.ID, g.Version); err != nil {
			t.Fatal(err)
		}
	}
}

// An app sends screens and no page views. Its screens, and what a phone or an assistant does by itself, say nothing of what a
// visitor wanted. Installing it does, for somebody who came from the project's site: an app sends its install before its
// first screen.
func TestSuggestInAnApp(t *testing.T) {
	s := newStore(t)
	ch := newClickHouse(t)
	s.ch = insights.NewExecutor(ch)
	events := doing(s.project, 5, "app_install", "", "")
	for i := range 6 {
		opened := at(10, 9, 10*i)
		for n, kind := range []string{
			"app_install", "app_open", "screen_view", "chapter_opened", "screen_view",
			"app_backgrounded", "app_foregrounded", "app_crashed", "app_close", "app_update", "app_open",
			"notification_received", "notification_dismissed", "ad_impression", "mcp_tools_listed", "mcp_user_input_requested",
		} {
			events = append(events, act(s.project, fmt.Sprintf("viewer-%d", i), kind, opened.Add(time.Duration(n)*time.Second), "", nil))
		}
	}
	testutil.InsertEvents(t.Context(), t, ch, events...)

	suggestions, err := s.Suggest(t.Context(), s.project, at(20, 12, 0))
	if err != nil {
		t.Fatal(err)
	}
	type shown struct {
		name   string
		counts Counts
	}
	var got []shown
	for _, each := range suggestions {
		got = append(got, shown{each.DisplayName, each.Counts})
	}
	want := []shown{
		{"App install", Counts{Visitors: 11, AfterArriving: 5}},
		{"Chapter opened", Counts{Visitors: 6, AfterArriving: 6}},
	}
	if !slices.Equal(got, want) {
		t.Errorf("suggestions = %+v, want %+v", got, want)
	}
}

// A project has no two goals of one name, so each suggestion needs its own, or setting the second would be refused.
func TestSuggestedNamesDiffer(t *testing.T) {
	s := newStore(t)
	ch := newClickHouse(t)
	s.ch = insights.NewExecutor(ch)
	const post = "/blog/how-to-choose-the-right-plan-for-your-team-part-" // longer than a name
	testutil.InsertEvents(t.Context(), t, ch, slices.Concat(
		doing(s.project, 10, "sign_up", "", ""),
		doing(s.project, 9, "click", "", "Sign Up"),
		doing(s.project, 8, "sign-up", "", ""),
		doing(s.project, 7, "sign.up", "", ""),
		doing(s.project, 6, "page_view", post+"one", ""),
		doing(s.project, 5, "page_view", post+"two", ""),
	)...)

	suggest := func() []Suggestion {
		t.Helper()
		got, err := s.Suggest(t.Context(), s.project, at(20, 12, 0))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := []string{
		"Sign up", "Sign Up (button)", "Sign up (event)", "Sign up (event 2)",
		"/blog/how-to-choose-the-right-plan-for-y", "/blog/how-to-choose-the-right-pla (page)",
	}
	var names []string
	for _, each := range suggest() {
		names = append(names, each.DisplayName)
	}
	if !slices.Equal(names, want) {
		t.Errorf("names = %q, want %q", names, want)
	}

	// One after another, with the names of the goals set before taken too.
	for range MaxPerProject {
		next := suggest()[0]
		s.create(t, next.DisplayName, next.Event)
	}
}

func TestEventFor(t *testing.T) {
	const auto, custom = commonv1.PropertySource_PROPERTY_SOURCE_AUTO, commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM
	on := func(kind string, filter commonv1.PropertyFilter_builder) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: &kind, Filters: []*commonv1.PropertyFilter{filter.Build()}}.Build()
	}
	page := func(paths ...string) *commonv1.EventFilter {
		return on("page_view", commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: paths, Source: auto.Enum(),
		})
	}
	with := func(kind, property, value string) *commonv1.EventFilter {
		return on(kind, commonv1.PropertyFilter_builder{
			Property: &property, Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: &value, Source: custom.Enum(),
		})
	}
	long := "/" + strings.Repeat("a", 1023)
	for _, c := range []struct {
		name                  string
		kind, property, value string
		want                  *commonv1.EventFilter
	}{
		{"a page", "page_view", "$pathname", "/pricing", page("/pricing", "/pricing/")},
		{"a page as its path ends with a slash", "page_view", "$pathname", "/pricing/", page("/pricing", "/pricing/")},
		{"the home page", "page_view", "$pathname", "/", page("/")},
		{"a page whose path is as long as a filter's value can be", "page_view", "$pathname", long, page(long)},
		{"a button", "click", "text", "Start free", with("click", "text", "Start free")},
		{"a screen", "screen_view", "screenName", "Home", with("screen_view", "screenName", "Home")},
		{"any other event", "invite_sent", "", "", commonv1.EventFilter_builder{Kind: proto.String("invite_sent")}.Build()},
	} {
		got := EventFor(c.kind, c.property, c.value)
		if err := protovalidate.Validate(got); err != nil || !proto.Equal(got, c.want) {
			t.Errorf("%s is %v, %v, want %v", c.name, got, err, c.want)
		}
	}
}

// A path can be as long as a filter's value, which leaves no room for a slash at its end.
func TestSuggestedPageWithALongPath(t *testing.T) {
	for length, want := range map[int]int{1023: 2, 1024: 1} {
		_, event := suggested("page_view", "/"+strings.Repeat("a", length-1))
		paths := event.GetFilters()[0].GetValues()
		if err := protovalidate.Validate(event); err != nil || len(paths) != want {
			t.Errorf("a path of %d characters is suggested as %d paths, %v, want %d", length, len(paths), err, want)
		}
	}
}
