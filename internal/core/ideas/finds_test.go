package ideas

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// invited is a lab with 500 visitors who came three a day until now. A third of them invite a friend, the others search, and of
// those who invite 9 in 10 sign up and come back, of the others 1 in 5.
func invited(t *testing.T) *lab {
	t.Helper()
	events := visitors("v", 500, at(126, 2, 0))
	for i := range events {
		events[i] = with(events[i], "$os", "Android")
	}
	return newLab(t, events...)
}

// count is the one number that a query returns.
func (s *store) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := s.pg.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// whole is an idea or a find with everything its test says.
func (l *lab) whole(t *testing.T, idea *ideasv1.Idea) *ideasv1.Idea {
	t.Helper()
	got, err := l.Get(t.Context(), l.project, idea.GetId())
	if err != nil {
		t.Fatalf("get %v: %v", idea, err)
	}
	return got
}

// searched is what pug tried for an outcome, as ListSearches has it.
func (l *lab) searched(t *testing.T, outcome *ideasv1.Outcome) *ideasv1.Search {
	t.Helper()
	all, err := l.Searches(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if proto.Equal(s.GetOutcome(), outcome) {
			return s
		}
	}
	t.Fatalf("no search for %v among %v", outcome, all)
	return nil
}

// find is the find about an event.
func find(t *testing.T, s *ideasv1.Search, kind string) *ideasv1.Idea {
	t.Helper()
	for _, f := range s.GetFinds() {
		if f.GetEvent().GetKind() == kind {
			return f
		}
	}
	t.Fatalf("pug didn't try %s: %v", kind, s)
	return nil
}

func (l *lab) goal(t *testing.T, name, kind string) string {
	t.Helper()
	g, err := l.goals.Create(t.Context(), l.project, name, does(kind))
	if err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func (l *lab) searches(t *testing.T, now time.Time, outcomes ...*ideasv1.Outcome) {
	t.Helper()
	for _, outcome := range outcomes {
		if err := l.search(t.Context(), l.project, outcome, now); err != nil {
			t.Fatal(err)
		}
	}
}

// What pug found isn't the project's idea until somebody takes it up: it isn't listed, takes none of its room, and makes its
// own ideas need no more people.
func TestAFindIsNotTheProjects(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight, signup)
	invite := find(t, l.searched(t, signup), "invite_sent")
	if invite.GetDisplayName() != "" || invite.GetTest().GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP || !invite.GetCreateTime().AsTime().Equal(lastNight) {
		t.Errorf("found %v, want that it holds up, first tried at %v and without a name", invite, lastNight)
	}
	l.check(t, l.project)
	id := invite.GetId()
	if _, err := l.Update(t.Context(), l.project, id, "Invites"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update = %v, want ErrNotFound", err)
	}
	if err := l.Delete(t.Context(), l.project, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete = %v, want ErrNotFound", err)
	}
	if _, err := l.Test(t.Context(), l.project, "", id, lastNight); !errors.Is(err, ErrNotFound) {
		t.Errorf("Test = %v, want ErrNotFound", err)
	}

	own := l.create(t, does("tour_taken"), signup)
	if got := l.count(t, "select tried_count from ideas where id = $1", own.GetId()); got != 1 {
		t.Errorf("the project's first idea counts as its %dth, want the 1st", got)
	}
}

// Whoever writes down what pug found already gets that, with its test and how many things had been tried by then. Else anybody
// could take a name that pug can't say anything about yet and have it tested as if it were the only one.
func TestAFindBecomesTheProjects(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	goal := l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight, signup)
	before := l.searched(t, signup)
	found := find(t, before, "invite_sent")
	tries := l.count(t, "select tried_count from ideas where id = $1", found.GetId())

	got := l.create(t, does("invite_sent"), signup)
	if got.GetId() != found.GetId() || !proto.Equal(got.GetTest(), l.whole(t, found).GetTest()) || !proto.Equal(got.GetCreateTime(), found.GetCreateTime()) {
		t.Errorf("wrote down %v, want what pug found: %v", got, found)
	}
	if got.GetOutcomeGoalId() != goal {
		t.Errorf("its outcome is goal %q, want %q", got.GetOutcomeGoalId(), goal)
	}
	l.check(t, l.project, got)
	if after := l.count(t, "select tried_count from ideas where id = $1", got.GetId()); after != tries {
		t.Errorf("it counts as the %dth tried, want still the %dth", after, tries)
	}
	if by := l.count(t, "select count(*) from ideas where id = $1 and created_by = $2", got.GetId(), l.person); by != 1 {
		t.Error("nobody is named as who wrote it down")
	}
	// It is in the list now, so it isn't among the finds. It was tried all the same, which an idea for something else wasn't.
	l.create(t, does("invite_sent"), comesBack())
	search := l.searched(t, signup)
	for _, f := range search.GetFinds() {
		if f.GetId() == got.GetId() {
			t.Errorf("it is still among what pug found: %v", f)
		}
	}
	if n := int64(len(before.GetFinds())); before.GetTriedCount() != n || search.GetTriedCount() != n {
		t.Errorf("tried %d and then %d things, want %d both times", before.GetTriedCount(), search.GetTriedCount(), n)
	}
}

// come are n visitors who do one thing each. So many in 100 of them sign up.
func come(name string, n int, first time.Time, every time.Duration, kind string, often int) (out []testutil.Event) {
	for i := range n {
		who, came := fmt.Sprint(name, i), first.Add(time.Duration(i)*every)
		out = append(out, sees(who, came, "/"), acts(who, came.Add(time.Minute), kind))
		if i*7%100 < often {
			out = append(out, acts(who, came.Add(5*time.Minute), "signup"))
		}
	}
	return out
}

// inTurns are visitors who come for 75 days from one on. Every other one invites a friend, and of those so many more sign up that it
// is enough for an idea's first test, and not for a later one.
func inTurns(from int) []testutil.Event {
	return append(come("a", 300, at(from, 2, 0), 6*time.Hour, "invite_sent", 40), come("b", 300, at(from, 5, 0), 6*time.Hour, "search", 30)...)
}

// What pug tries has the wider range from its first search on, and keeps it when somebody takes it up. Else what pug can't say yet
// could hold up the next night, with nothing new. Nor does that range get any wider with what pug tries later.
func TestAFindKeepsItsRange(t *testing.T) {
	signup := reaches(does("signup"))
	events := inTurns(205)
	l := newLab(t, events...)
	insert(t, l.ch, l.other, events)
	own := l.createIn(t, l.other, does("invite_sent"), signup)
	if got, err := l.Test(t.Context(), l.other, "", own.GetId(), lastNight); err != nil || got.GetTest().GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP {
		t.Fatalf("an idea's first test says %v, %v, want that it holds up, or the width decides nothing here", got.GetTest(), err)
	}

	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight.Add(-7*day), signup)
	tried := func() *ideasv1.Idea { return l.whole(t, find(t, l.searched(t, signup), "invite_sent")) }
	if got := tried().GetTest(); got.GetVerdict() != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
		t.Errorf("the first search says %v, want that it needs more people", got)
	}
	insert(t, l.ch, l.project, come("c", 120, at(284, 2, 0), time.Hour, "film_watched", 30))
	l.searches(t, lastNight, signup) // tries the film as well
	before := tried()
	l.create(t, does("invite_sent"), signup)
	got, err := l.Test(t.Context(), l.project, "", before.GetId(), lastNight.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if was, is := before.GetTest(), got.GetTest(); is.GetVerdict() != was.GetVerdict() || !proto.Equal(is.GetComparison(), was.GetComparison()) {
		t.Errorf("as the project's idea its test is %v, want still %v", is, was)
	}
}

// What somebody deleted is something that pug can look at like any other. It keeps what was known about it, and not its name.
func TestADeletedIdeaComesBackAsAFind(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	own := l.create(t, does("invite_sent"), signup)
	if _, err := l.Update(t.Context(), l.project, own.GetId(), "Invites"); err != nil {
		t.Fatal(err)
	}
	tested, err := l.Test(t.Context(), l.project, "", own.GetId(), lastNight)
	if err != nil {
		t.Fatal(err)
	}
	l.delete(t, own)
	l.searches(t, lastNight.Add(day), signup)
	got := find(t, l.searched(t, signup), "invite_sent")
	if got.GetId() != own.GetId() || got.GetDisplayName() != "" || !got.GetCreateTime().AsTime().Equal(own.GetCreateTime().AsTime()) {
		t.Errorf("found %v, want the idea that was deleted: %v", got, own)
	}
	if test := got.GetTest(); test.GetVerdict() != tested.GetTest().GetVerdict() || !test.GetTestTime().AsTime().Equal(lastNight.Add(day)) {
		t.Errorf("its test is %v, want the one after %v", test, tested.GetTest())
	}
	l.check(t, l.project)
}

// A deleted idea was tried, so the project's next one for the same outcome needs more people. That stays so while pug tries it, and
// once nothing of it is left but its keys.
func TestADeletedIdeaStaysTried(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	goal := l.goal(t, "Sign up", "signup")
	l.delete(t, l.create(t, does("invite_sent"), signup))
	l.searches(t, lastNight, signup)
	find(t, l.searched(t, signup), "invite_sent")
	second := l.create(t, does("tour_taken"), signup)
	if got := l.count(t, "select tried_count from ideas where id = $1", second.GetId()); got != 2 {
		t.Errorf("the project's second idea counts as its %dth", got)
	}
	if err := l.goals.Delete(t.Context(), l.project, goal, 1); err != nil {
		t.Fatal(err)
	}
	l.exec(t, "update projects set create_time = $1", at(1, 0, 0))
	if err := l.searchPass(t.Context(), lastNight.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := l.count(t, "select count(*) from ideas where delete_time is not null and outcome->'sameDayEvent' is not null"); got != 0 {
		t.Errorf("without the goal, %d of what was tried for it can still be read, want none", got)
	}
	third := l.create(t, does("help_opened"), signup)
	if got := l.count(t, "select tried_count from ideas where id = $1", third.GetId()); got != 3 {
		t.Errorf("without the goal, the project's third idea counts as its %dth", got)
	}
}

// The app writes down a page with and without a slash at its path's end, and somebody else perhaps only without. Two goals can
// have the same event, and then the first one is named.
func TestAPageHoweverItIsWritten(t *testing.T) {
	l := newLab(t)
	page := does("page_view", in("$pathname", "/pricing", "/pricing/"))
	first, err := l.goals.Create(t.Context(), l.project, "See the prices", page)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.goals.Create(t.Context(), l.project, "Look at prices", page); err != nil {
		t.Fatal(err)
	}
	if got := l.create(t, does("page_view", is("$pathname", "/pricing")), comesBack()).GetGoalId(); got != first.ID {
		t.Errorf("the page is goal %q, want %q", got, first.ID)
	}
	if got := l.create(t, does("tour_taken"), reaches(page)).GetOutcomeGoalId(); got != first.ID {
		t.Errorf("reaching it is goal %q, want %q", got, first.ID)
	}
}

// What somebody does can be worth nothing for one outcome and a lot for another, so each says what else it is good for.
func TestWhatElseItIsGoodFor(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	goal := l.goal(t, "Sign up", "signup")
	l.goal(t, "Buy", "purchase") // which nobody did
	own := l.create(t, does("tour_taken"), comesBack())
	says := func(idea *ideasv1.Idea) string {
		return fmt.Sprintf("a step to %q, holds up for coming back: %t, and for %q, is goal %q", idea.GetStepToGoalIds(),
			idea.GetHoldsUpForSecondWeekReturn(), idea.GetHoldsUpForGoalIds(), idea.GetGoalId())
	}
	// Before the first search nothing is known of anything.
	if got, want := says(own), `a step to [], holds up for coming back: false, and for [], is goal ""`; got != want {
		t.Errorf("a new idea is %s, want %s", got, want)
	}
	l.searches(t, lastNight, comesBack(), signup)
	back, up := l.searched(t, comesBack()), l.searched(t, signup)
	for _, c := range []struct {
		name string
		idea *ideasv1.Idea
		want string
	}{
		// 7 in 10 of those who sign up had invited somebody before, and 3 in 10 had searched.
		{"inviting, for coming back", find(t, back, "invite_sent"), fmt.Sprintf(`a step to [%[1]q], holds up for coming back: false, and for [%[1]q], is goal ""`, goal)},
		{"inviting, for signing up", find(t, up, "invite_sent"), fmt.Sprintf(`a step to [%q], holds up for coming back: true, and for [], is goal ""`, goal)},
		{"searching, for coming back", find(t, back, "search"), `a step to [], holds up for coming back: false, and for [], is goal ""`},
		{"signing up, for coming back", find(t, back, "signup"), fmt.Sprintf(`a step to [], holds up for coming back: false, and for [], is goal %q`, goal)},
	} {
		if got := says(c.idea); got != c.want {
			t.Errorf("%s: it is %s, want %s", c.name, got, c.want)
		}
		if got := says(l.whole(t, c.idea)); got != c.want {
			t.Errorf("%s: alone it is %s, want %s", c.name, got, c.want)
		}
	}
	// The project's own ideas say it as well, also right after somebody made one of what pug tried.
	invites := l.create(t, does("invite_sent"), comesBack())
	want := says(find(t, back, "invite_sent"))
	if got := says(invites); got != want {
		t.Errorf("as the project's idea it is %s, want %s", got, want)
	}
	listed, err := l.List(t.Context(), l.project)
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed %v, %v, want both ideas", listed, err)
	}
	for _, idea := range listed {
		if idea.GetId() == invites.GetId() && says(idea) != want {
			t.Errorf("in the list it is %s, want %s", says(idea), want)
		}
	}
	if got := says(find(t, l.searched(t, signup), "invite_sent")); got != says(find(t, up, "invite_sent")) {
		t.Errorf("for signing up, inviting is now %s, want still %s", got, says(find(t, up, "invite_sent")))
	}
	// What only the project tried counts as well, but not what pug's last search left out, since nobody does it any more.
	l.exec(t, `update ideas set test = '{"verdict": "VERDICT_HOLDS_UP"}', test_time = $2 where id = $1`, own.GetId(), lastNight)
	if got := l.create(t, does("tour_taken"), signup); !got.GetHoldsUpForSecondWeekReturn() {
		t.Errorf("for signing up, the tour is %s, want that it holds up for coming back", says(got))
	}
	l.searches(t, lastNight.Add(40*day), signup)
	if got := l.whole(t, invites); len(got.GetHoldsUpForGoalIds()) != 0 {
		t.Errorf("40 days later inviting is %s, want that it holds up for no goal", says(got))
	}
}
