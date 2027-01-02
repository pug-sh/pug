package ideas

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/goals"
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
	if err := l.ForgetGoals(t.Context()); err != nil {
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

// waits returns once so many wait for a lock in the test's database, and fails when the last of them ends without having to.
func waits[T any](t *testing.T, s *store, many int, ended <-chan T) {
	t.Helper()
	for s.count(t, "select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'") < many {
		select {
		case got := <-ended:
			t.Fatalf("nobody waited for the lock: %v", got)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A search that is stored while somebody opens the page is there as a whole or not at all: what it found belongs to the people that
// it counted.
func TestSearchesAreOfOneMoment(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight.Add(-7*day), signup)
	before := l.searched(t, signup)
	tx, err := l.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), "lock table ideas in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	opened := make(chan []*ideasv1.Search, 1)
	go func() {
		all, err := l.Searches(t.Context(), l.project)
		if err != nil {
			t.Error(err)
		}
		opened <- all
	}()
	waits(t, l.store, 1, opened) // it has read what the last search counted, and not yet what it found
	if err := NewService(tx, l, goals.NewService(tx, l)).search(t.Context(), l.project, signup, lastNight); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := <-opened; len(got) != 1 || !proto.Equal(got[0], before) {
		t.Errorf("while the next search was stored, the page had %v, want the one before: %v", got, before)
	}
	after := l.searched(t, signup)
	if after.GetArrivalCount() == before.GetArrivalCount() || proto.Equal(find(t, after, "invite_sent"), find(t, before, "invite_sent")) {
		t.Fatal("both searches say the same, so nothing was tested here")
	}
}

// Opening the page takes one connection to Postgres. If it took a second one while it holds the first, enough people who open it at
// once would all wait for each other.
func TestSearchesTakeOneConnection(t *testing.T) {
	s := newStore(t)
	config := s.pg.Config()
	config.MaxConns, config.MinConns, config.MinIdleConns = 1, 0, 0
	one, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := NewService(one, nil, goals.NewService(one, nil)).Searches(ctx, s.project); err != nil {
		t.Errorf("with one connection: %v", err)
	}
}

// A server of the version before runs beside this one during a rollout, and alone when somebody goes back to it. What pug tried
// looks to it like something that somebody deleted, so it takes that over, and can delete it. It knows nothing of who tried it.
func TestAnOlderServerTakesOverAFind(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	goal := l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight.Add(-7*day), signup)
	kept, deleted := find(t, l.searched(t, signup), "invite_sent"), find(t, l.searched(t, signup), "search")
	for _, f := range []*ideasv1.Idea{kept, deleted} { // as its RestoreIdea does
		l.exec(t, "update ideas set delete_time = null, event = event, outcome = outcome where project_id = $1 and id = $2", l.project, f.GetId())
	}
	l.exec(t, `update ideas set delete_time = now(), display_name = '', event = null, outcome = null
		where project_id = $1 and id = $2 and delete_time is null`, l.project, deleted.GetId()) // as its DeleteIdea does

	next := l.create(t, does("tour_taken"), signup)
	if got := l.count(t, "select tried_count from ideas where id = $1", next.GetId()); got != 3 {
		t.Errorf("the project's next idea counts as its %dth, want the 3rd after those two", got)
	}
	// Neither what a search tidies up nor the end of the goal takes what is the project's own, or that the other one was tried.
	l.exec(t, "update ideas set search_time = $2 where id = $1", kept.GetId(), lastNight.Add(-366*day))
	l.searches(t, lastNight, signup)
	if err := l.goals.Delete(t.Context(), l.project, goal, 1); err != nil {
		t.Fatal(err)
	}
	if err := l.ForgetGoals(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.whole(t, kept)
	l.whole(t, next)
	stored := func() [2]int {
		return [2]int{l.count(t, "select count(*) from ideas"), l.count(t, "select count(*) from ideas where delete_time is null")}
	}
	if got, want := stored(), [2]int{3, 2}; got != want {
		t.Errorf("%d are stored and %d of them the project's, want %d and %d", got[0], got[1], want[0], want[1])
	}
	migrations := testutil.PostgresMigrations(t, &testutil.TestPostgres{PgW: l.pg})
	if _, err := migrations.DownTo(t.Context(), 69); err != nil {
		t.Fatal(err)
	}
	if got, want := stored(), [2]int{3, 2}; got != want {
		t.Errorf("without the searches, %d are stored and %d of them the project's, want %d and %d", got[0], got[1], want[0], want[1])
	}
	l.exec(t, olderDelete, kept.GetId()) // nothing of the tries is left that could refuse it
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
