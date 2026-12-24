package goals

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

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
		{visitors: 7, kind: "scroll"},
		{visitors: 8, kind: "trial_started"},
	} {
		for i := range d.visitors {
			visitor := fmt.Sprintf("%s%s%s-%d", d.kind, d.path, d.text, i)
			arrived := at(10, 9, i)
			var custom map[string]string
			if d.text != "" {
				custom = map[string]string{"text": d.text}
			}
			events = append(events, act(s.project, visitor, "page_view", arrived, "/", nil),
				act(s.project, visitor, d.kind, arrived.Add(time.Minute), d.path, custom))
		}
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

	// An assistant may set the goal without the source that the suggestion names, and the app may send an empty value.
	empty := page("/blog", "/blog/")
	empty.GetFilters()[0].SetValue("")
	for _, set := range []struct {
		how   string
		event *commonv1.EventFilter
	}{{"as suggested", blog.Event}, {"without a source", visited("/blog", "/blog/")}, {"with an empty value", empty}} {
		g := s.create(t, "Blog", set.event)
		check("with a goal on the blog, set "+set.how, want[:3])
		if err := s.Delete(t.Context(), s.project, g.ID, g.Version); err != nil {
			t.Fatal(err)
		}
	}
}
