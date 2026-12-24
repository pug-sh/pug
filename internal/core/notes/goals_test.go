package notes

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// pageView is the event of a goal that visitors reach by opening the page path.
func pageView(path string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{
		Kind: proto.String("page_view"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String(attribution.PropPathname),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
			Values:   []string{path, path + "/"},
		}.Build()},
	}.Build()
}

// opening gives project n visitors with no referrer within an hour of from, each opening the page path a minute after
// their first page view.
func opening(project, prefix string, n int, from time.Time, path string) []testutil.Event {
	events := visits(project, prefix, n, from, time.Hour, "")
	for _, e := range slices.Clone(events) {
		events = append(events, act(project, e.DistinctID, "page_view", e.OccurTime.Add(time.Minute), path, nil))
	}
	return events
}

// goal saves a goal of the project's.
func (f *fixture) goal(t *testing.T, project, name string, event *commonv1.EventFilter) goals.Goal {
	t.Helper()
	g, err := goals.NewService(f.pg, nil).Create(t.Context(), project, name, event)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// oneSource returns the project's only traffic source note, and fails unless it has one.
func (f *fixture) oneSource(t *testing.T, project string) storedSource {
	t.Helper()
	got := f.sourceNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	return got[0]
}

// goalOutcome is how visitors of a note reached g, with pending more who still can, on top of usual in as much time.
func goalOutcome(g goals.Goal, visitors, pending int64, usual float64) *annotationsv1.GoalOutcome {
	return annotationsv1.GoalOutcome_builder{
		GoalId: proto.String(g.ID), GoalEtag: proto.String(g.Etag()), DisplayName: proto.String(g.DisplayName),
		VisitorCount: proto.Int64(visitors), PendingVisitorCount: proto.Int64(pending), UsualVisitorsInSpan: proto.Float64(usual),
	}.Build()
}

// A project's goals take the place of pug's guess at a next step. A visitor counts for each goal they reach, and landing on
// a goal's page isn't reaching it.
func TestGoalsReplaceTheGuess(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	contact, pricing := f.goal(t, p, "Contact", pageView("/contact")), f.goal(t, p, "Pricing", pageView("/pricing"))

	// Each of the 28 days before has the project's one visitor and 2 who open the first, and every other day 1 who opens
	// the second.
	var events []testutil.Event
	for d := -24; d <= 3; d++ {
		events = append(events, opening(p, fmt.Sprintf("contact%d", d), 2, at(d, 12, 0), "/contact")...)
		if d%2 == 0 {
			events = append(events, opening(p, fmt.Sprintf("pricing%d", d), 1, at(d, 12, 0), "/pricing/")...)
		}
	}
	const n, referrer = 20, "news.example.com"
	for i, e := range onDay(p, n, 4, referrer) {
		later := e.OccurTime.Add(5 * time.Minute)
		switch {
		case i == 0: // both
			events = append(events, act(p, e.DistinctID, "page_view", later, "/pricing", nil),
				act(p, e.DistinctID, "page_view", later.Add(time.Minute), "/contact", nil))
		case i < 6:
			events = append(events, act(p, e.DistinctID, "page_view", later, "/contact", nil))
		case i < 8: // lands on it
			e.Auto[attribution.PropPathname] = "/contact"
		case i < 11:
			events = append(events, act(p, e.DistinctID, "page_view", later, "/pricing", nil))
		case i < 16: // what pug would guess
			events = append(events, click(p, e.DistinctID, later, "Start free"))
		}
		events = append(events, e)
	}
	f.insert(t, events...)

	svc := f.on()
	check := func(now time.Time, wrote Result, reached []*annotationsv1.GoalOutcome, said string) {
		t.Helper()
		wrote.Candidates = 1
		if res := sourcePass(t, svc, now); res != wrote {
			t.Errorf("the pass at %s: result = %+v, want %+v", now, res, wrote)
		}
		got := f.oneSource(t, p)
		want := annotationsv1.TrafficSourceOutcome_builder{
			VisitorCount: proto.Int64(n), UsualVisitorCount: proto.Int64(28 + 56 + 14), Goals: reached,
		}.Build()
		if o := got.details.GetOutcome(); !proto.Equal(o, want) {
			t.Errorf("the pass at %s: outcome = %v, want %v", now, o, want)
		}
		if want := "20 visitors from news.example.com on Mar 4, usually none. " + said; got.text != want {
			t.Errorf("the pass at %s: text = %q, want %q", now, got.text, want)
		}
	}
	check(sourceNow, Result{Written: 1}, []*annotationsv1.GoalOutcome{goalOutcome(contact, 6, 14, 2), goalOutcome(pricing, 4, 16, 0.5)},
		"Contact: 6 of them (30%) so far, on top of the usual 2 in that time. Pricing: 4 of them (20%) so far, on top of the usual 1.")

	last, _ := surgeVisitor(n-1, n, 4, referrer) // came at 19:24
	f.insert(t, act(p, last, "page_view", at(4, 20, 6), "/contact", nil))
	check(at(4, 20, 10), Result{Extended: 1}, []*annotationsv1.GoalOutcome{goalOutcome(contact, 7, 13, 2), goalOutcome(pricing, 4, 16, 0.5)},
		"Contact: 7 of them (35%) so far, on top of the usual 2 in that time. Pricing: 4 of them (20%) so far, on top of the usual 1.")

	// Then the last of them run out of time, and nothing else changes.
	final := []*annotationsv1.GoalOutcome{goalOutcome(contact, 7, 0, 2), goalOutcome(pricing, 4, 0, 0.5)}
	said := "Contact: 7 of them (35%) within a day, on top of the usual 2 in that time. Pricing: 4 of them (20%), on top of the usual 1."
	check(at(5, 23, 50), Result{Extended: 1}, final, said)
	check(at(5, 23, 55), Result{}, final, said)
}

// Where people sign in on another site, which gives them another id, nobody cookieless is ever seen to. Saying that none of
// a surge's cookieless visitors did would be wrong, unless one did.
func TestGoalPugCannotSeeIsNotCounted(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	g := f.goal(t, p, "Signed in", commonv1.EventFilter_builder{Kind: proto.String("signin")}.Build())
	members := visits(p, "member", 5, at(1, 12, 0), time.Hour, "")
	for _, e := range slices.Clone(members) {
		members = append(members, act(p, e.DistinctID, "signin", e.OccurTime.Add(time.Minute), "", nil))
	}
	f.insert(t, members...)
	f.insert(t, visits(p, "cookieless-old", 5, at(2, 12, 0), time.Hour, "")...)

	// Most of the first's visitors are cookieless, and most of the second's aren't.
	const cookieless, known = "news.example.com", "blog.example.net"
	some := visits(p, "some", 8, at(4, 8, 0), 12*time.Hour, cookieless)
	f.insert(t, some...)
	f.insert(t, visits(p, "cookieless-most", 12, at(4, 8, 0), 12*time.Hour, cookieless)...)
	f.insert(t, visits(p, "most", 12, at(4, 8, 0), 12*time.Hour, known)...)
	f.insert(t, visits(p, "cookieless-some", 8, at(4, 8, 0), 12*time.Hour, known)...)

	svc := f.on()
	check := func(pass string, now time.Time, wrote Result, ofCookieless *annotationsv1.GoalOutcome) {
		t.Helper()
		wrote.Candidates = 2
		if res := sourcePass(t, svc, now); res != wrote {
			t.Errorf("%s: result = %+v, want %+v", pass, res, wrote)
		}
		notes := f.sourceNotes(t, p)
		for domain, want := range map[string]*annotationsv1.GoalOutcome{cookieless: ofCookieless, known: goalOutcome(g, 0, 20, 5.0/28)} {
			got := notesOf(notes, domain)
			if len(got) != 1 {
				t.Fatalf("%s: %d notes of %s, want 1", pass, len(got), domain)
			}
			if o := got[0].details.GetOutcome().GetGoals(); len(o) != 1 || !proto.Equal(o[0], want) {
				t.Errorf("%s: goals of the visitors from %s = %v, want %v", pass, domain, o, want)
			}
		}
	}
	unseen := goalOutcome(g, 0, 0, 5.0/28)
	unseen.ClearVisitorCount()
	unseen.ClearPendingVisitorCount()
	check("the first pass", sourceNow, Result{Written: 2}, unseen)
	check("nothing new", sourceNow.Add(passEvery), Result{}, unseen)

	f.insert(t, act(p, some[0].DistinctID, "signin", some[0].OccurTime.Add(time.Hour), "", nil))
	check("one signed in", sourceNow.Add(2*passEvery), Result{Extended: 1}, goalOutcome(g, 1, 19, 5.0/28))
}

// A visitor reaches a goal within a day of arriving, after midnight too, and also when its page is the first that they open
// the next day. goals.Service.Count counts the project's visitors by the same rule.
func TestGoalReachedTheNextDay(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	g := f.goal(t, p, "Pricing", pageView("/pricing"))
	const referrer = "news.example.com"
	surge := onDay(p, 20, 4, referrer)
	back := surge[19] // lands on it at 19:24, and opens it again in the morning
	back.Auto[attribution.PropPathname] = "/pricing"
	last := visits(p, "last", 1, at(4, 23, 59), time.Minute, referrer)[0]
	f.insert(t, append(surge, last,
		act(p, last.DistinctID, "page_view", at(5, 0, 1), "/pricing", nil),
		act(p, back.DistinctID, "page_view", at(5, 9, 0), "/pricing", nil))...)

	if res := sourcePass(t, f.on(), at(5, 23, 50)); res.Written != 1 {
		t.Fatalf("result = %+v, want 1 written", res)
	}
	o := f.oneSource(t, p).details.GetOutcome()
	if want := goalOutcome(g, 2, 0, 0); len(o.GetGoals()) != 1 || !proto.Equal(o.GetGoals()[0], want) {
		t.Errorf("outcome = %v, want its goal to be %v", o, want)
	}
}

// A note that pug still updates follows the project's goals within a pass, usual number and all. A finished one stays.
func TestGoalSetDuringASurge(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	// Each of the 28 days before has the project's one visitor, 2 who click "Start free" and 1 who opens /contact.
	var events []testutil.Event
	for d := -24; d <= 3; d++ {
		events = append(events, stepping(p, fmt.Sprintf("clicking%d", d), 2, at(d, 12, 0), time.Hour)...)
		events = append(events, opening(p, fmt.Sprintf("contact%d", d), 1, at(d, 12, 0), "/contact")...)
	}
	const n = 20
	surge := onDay(p, n, 4, "news.example.com")
	events = append(events, surge...)
	for i, e := range surge[:7] {
		if i < 4 {
			events = append(events, click(p, e.DistinctID, e.OccurTime.Add(time.Minute), "Start free"))
		} else {
			events = append(events, act(p, e.DistinctID, "page_view", e.OccurTime.Add(time.Minute), "/contact", nil))
		}
	}
	f.insert(t, events...)

	guess := annotationsv1.TrafficSourceOutcome_builder{
		VisitorCount: proto.Int64(n), NextStepVisitorCount: proto.Int64(4), PendingVisitorCount: proto.Int64(16),
		UsualVisitorCount: proto.Int64(28 * 4), UsualNextStepVisitorCount: proto.Int64(28 * 2), UsualNextStepVisitorsInSpan: proto.Float64(2),
	}.Build()
	reached := func(g goals.Goal) *annotationsv1.TrafficSourceOutcome {
		return annotationsv1.TrafficSourceOutcome_builder{
			VisitorCount: proto.Int64(n), UsualVisitorCount: proto.Int64(28 * 4),
			Goals: []*annotationsv1.GoalOutcome{goalOutcome(g, 3, 17, 1)},
		}.Build()
	}
	svc := f.on()
	check := func(pass string, now time.Time, wrote Result, want *annotationsv1.TrafficSourceOutcome) {
		t.Helper()
		if res := sourcePass(t, svc, now); res != wrote {
			t.Errorf("%s: result = %+v, want %+v", pass, res, wrote)
		}
		if got := f.oneSource(t, p).details.GetOutcome(); !proto.Equal(got, want) {
			t.Errorf("%s: outcome = %v, want %v", pass, got, want)
		}
	}
	extended := Result{Candidates: 1, Extended: 1}
	check("no goal", sourceNow, Result{Candidates: 1, Written: 1}, guess)

	g := f.goal(t, p, "Contact", pageView("/contact"))
	check("a goal is set", sourceNow.Add(passEvery), extended, reached(g))
	check("nothing changed", sourceNow.Add(2*passEvery), Result{Candidates: 1}, reached(g))

	service := goals.NewService(f.pg, nil)
	g, err := service.Update(t.Context(), p, g.ID, g.Version, "Wrote to us", nil)
	if err != nil {
		t.Fatal(err)
	}
	check("the goal is renamed", sourceNow.Add(3*passEvery), extended, reached(g))

	if err := service.Delete(t.Context(), p, g.ID, g.Version); err != nil {
		t.Fatal(err)
	}
	check("the goal is removed", sourceNow.Add(4*passEvery), extended, guess)

	f.goal(t, p, "Contact", pageView("/contact"))
	check("a goal is set two days later", at(6, 20, 5), Result{}, guess)
}

// passWithoutGoals runs svc's pass at now with its reads of the projects' goals failing.
func (f *fixture) passWithoutGoals(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	rename := func(from, to string) {
		t.Helper()
		if _, err := f.pg.Exec(t.Context(), "alter table "+from+" rename to "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("goals", "goals_away")
	res, err := svc.Pass(t.Context(), now)
	rename("goals_away", "goals")
	if err == nil {
		t.Errorf("the pass at %s reports no failed read", now)
	}
	return res["traffic_source"]
}

// A note is worth having without its goals, and one with nothing else new keeps those it has.
func TestFailedGoalsReadCostsOnlyTheOutcome(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	g := f.goal(t, p, "Contact", pageView("/contact"))
	const n, referrer = 20, "news.example.com"
	surge := visits(p, "early", n, at(4, 12, 0), 9*time.Minute, referrer)
	f.insert(t, surge...)
	f.insert(t, act(p, surge[0].DistinctID, "page_view", surge[0].OccurTime.Add(time.Minute), "/contact", nil))
	late := func() { f.insert(t, visits(p, "late", n, at(4, 12, 10), 4*time.Minute, referrer)...) }

	svc := f.on()
	for _, pass := range []struct {
		name   string
		before func()
		run    func(*testing.T, *Service, time.Time) Result
		at     time.Time
		wrote  Result
		want   []*annotationsv1.GoalOutcome
	}{
		{"a new note", func() {}, f.passWithoutGoals, at(4, 12, 10), Result{Written: 1}, nil},
		{"the read works again", func() {}, sourcePass, at(4, 12, 11), Result{Extended: 1}, []*annotationsv1.GoalOutcome{goalOutcome(g, 1, n-1, 0)}},
		{"nothing new", func() {}, f.passWithoutGoals, at(4, 12, 11), Result{}, []*annotationsv1.GoalOutcome{goalOutcome(g, 1, n-1, 0)}},
		{"more visitors", late, f.passWithoutGoals, at(4, 12, 15), Result{Extended: 1}, nil},
		{"and it works again", func() {}, sourcePass, at(4, 12, 16), Result{Extended: 1}, []*annotationsv1.GoalOutcome{goalOutcome(g, 1, 2*n-1, 0)}},
	} {
		pass.before()
		pass.wrote.Candidates = 1
		if res := pass.run(t, svc, pass.at); res != pass.wrote {
			t.Errorf("%s: result = %+v, want %+v", pass.name, res, pass.wrote)
		}
		got := f.oneSource(t, p).details.GetOutcome()
		if !slices.EqualFunc(got.GetGoals(), pass.want, func(a, b *annotationsv1.GoalOutcome) bool { return proto.Equal(a, b) }) {
			t.Errorf("%s: goals = %v, want %v", pass.name, got.GetGoals(), pass.want)
		}
	}
}
