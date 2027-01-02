package ideas

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func kinds(finds []*ideasv1.Idea) (out []string) {
	for _, f := range finds {
		out = append(out, f.GetEvent().GetKind())
	}
	return out
}

// doing are n visitors who come from first on, one every hour, and do one thing each.
func doing(name string, n int, first time.Time, kind string) []testutil.Event {
	var out []testutil.Event
	for i := range n {
		who, came := fmt.Sprint(name, i), first.Add(time.Duration(i)*time.Hour)
		out = append(out, sees(who, came, "/"), acts(who, came.Add(time.Minute), kind))
	}
	return out
}

func TestASearch(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	goal := l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight, comesBack(), signup)

	all, err := l.Searches(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || !proto.Equal(all[0].GetOutcome(), comesBack()) || !proto.Equal(all[1].GetOutcome(), signup) || all[1].GetOutcomeGoalId() != goal {
		t.Fatalf("searches = %v, want one for coming back and one for goal %q", all, goal)
	}
	// Who counts for coming back came from 28 days after the first visitors on, and two weeks ago at the latest. What is clear after
	// 90 days is tested on those alone.
	for i, c := range []struct {
		of, near numbers
		finds    []string
	}{
		{among(89, 450), among(222, 450), []string{"search", "signup", "invite_sent"}},
		{among(0, 492), among(222, 492), []string{"search", "invite_sent"}}, // signing up is no reason to sign up
	} {
		s := all[i]
		if s.GetArrivalCount() != c.of.came || s.GetTriedCount() != int64(len(c.finds)) || !s.GetSearchTime().AsTime().Equal(lastNight) {
			t.Errorf("%v: tried %d things on %d at %v, want %d on %d at %v", s.GetOutcome(), s.GetTriedCount(), s.GetArrivalCount(), s.GetSearchTime().AsTime(),
				len(c.finds), c.of.came, lastNight)
		}
		if s.HasNeededArrivalCount() || s.HasExpectedTime() {
			t.Errorf("%v: %v, want no estimate once there is an answer", s.GetOutcome(), s)
		}
		if got := kinds(s.GetFinds()); !slices.Equal(got, c.finds) {
			t.Errorf("%v: tried %q, want %q", s.GetOutcome(), got, c.finds)
		}
		invite := find(t, s, "invite_sent")
		held := invite.GetTest()
		if held.GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP || held.GetDidCount() != c.near.invited || held.GetArrivalCount() != c.near.came {
			t.Errorf("%v: %v, %d of %d did it, want that it holds up, %d of %d", s.GetOutcome(), held.GetVerdict(), held.GetDidCount(), held.GetArrivalCount(),
				c.near.invited, c.near.came)
		}
		// Most of a test's size, which a list of 60 has no use for.
		if c := held.GetComparison(); len(c.GetMonths())+len(c.GetThirds())+len(c.GetSystems()) > 0 {
			t.Errorf("%v: a listed find has months, thirds or systems: %v", s.GetOutcome(), c)
		}
		if c := l.whole(t, invite).GetTest().GetComparison(); len(c.GetMonths()) == 0 || len(c.GetThirds()) != 3 || len(c.GetSystems()) == 0 {
			t.Errorf("%v: the find alone has %v, want it with its months, thirds and systems", s.GetOutcome(), c)
		}
	}
}

// comers are n people who come one an hour. Each does the same, which is nothing or a few kinds of events with spaces between them,
// and one in so many reaches the outcome, or nobody when that is 0.
type comers struct {
	n           int
	first       time.Time
	system, did string
	oneIn       int
}

// While nothing has an answer, a search says how many that takes, and when so many will have come if they go on as they do.
func TestASearchWithoutAnAnswer(t *testing.T) {
	// Half of these search, and the other half reach the outcome. They come within 91 hours.
	halves := func(first time.Time) []comers { return []comers{{90, first, "", "search", 0}, {90, first, "", "", 1}} }
	// The project's first visitors, who come an hour apart as well. New people count from 28 days after the first hundredth of everybody.
	settled := comers{10, at(200, 5, 0), "", "search", 0}
	for _, c := range []struct {
		name       string
		outcome    *ideasv1.Outcome
		own        *commonv1.EventFilter // what the project has as an idea about it
		came       []comers
		arrivals   int64
		cookieless int64 // people without cookies who came as well
		counting   time.Time
		needed     int64
		expected   time.Time
	}{
		{
			name: "a goal", outcome: reaches(does("signup")), came: halves(at(286, 5, 0)), arrivals: 180,
			needed: 1300, expected: at(313, 12, 12), // 1296 of them
		},
		{
			// Those who search also look something up, so that is only another name for what has its own test.
			name: "a goal, and most do what the project has as an idea", outcome: reaches(does("signup")), own: does("looked_up"),
			came:     []comers{{90, at(286, 5, 0), "", "search looked_up", 0}, {90, at(286, 5, 0), "", "", 1}, {30, at(286, 5, 0), "", "film_watched", 0}},
			arrivals: 210, needed: 3600, expected: at(349, 21, 48), // 3528 of them, as one in seven watches the film
		},
		{
			name: "coming back", outcome: comesBack(), came: append(halves(at(272, 5, 0)), settled), arrivals: 180, cookieless: 2,
			counting: at(228, 6, 0), needed: 470, expected: at(296, 0, 52), // 467 of them, and by then their second week is over
		},
		{
			name: "it takes more than a year", outcome: reaches(does("signup")),
			came: []comers{{12, at(200, 5, 0), "", "search", 0}, {12, at(200, 5, 0), "", "", 1}}, arrivals: 24,
		},
		{
			name: "so many have come, but nobody is like those who search", outcome: comesBack(),
			came:     []comers{settled, {240, at(265, 5, 0), "iOS", "search", 2}, {240, at(265, 5, 0), "Android", "", 2}},
			arrivals: 480, counting: at(228, 9, 0),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var events []testutil.Event
			for i, g := range c.came {
				for j := range g.n {
					who, came := fmt.Sprint(i, " ", j), g.first.Add(time.Duration(j)*time.Hour)
					events = append(events, with(sees(who, came, "/"), "$os", g.system))
					for kind := range strings.FieldsSeq(g.did) {
						events = append(events, acts(who, came.Add(time.Minute), kind))
					}
					if g.oneIn > 0 && j%g.oneIn == 0 {
						events = append(events, acts(who, came.Add(2*time.Minute), "signup"), sees(who, came.Add(8*day), "/"))
					}
				}
			}
			for i := range c.cookieless {
				events = append(events, sees(fmt.Sprint("cookieless-", i), at(274, 9, int(i)), "/"))
			}
			l := newLab(t, events...)
			l.goal(t, "Sign up", "signup")
			if c.own != nil {
				l.create(t, c.own, c.outcome)
			}
			l.searches(t, lastNight, c.outcome)
			s := l.searched(t, c.outcome)
			for _, f := range s.GetFinds() {
				if v := f.GetTest().GetVerdict(); answered(v) {
					t.Fatalf("%v is %v, want no answer", f.GetEvent(), v)
				}
			}
			if s.GetArrivalCount() != c.arrivals || s.GetCookielessCount() != c.cookieless {
				t.Errorf("%d people came, %d without cookies, want %d and %d", s.GetArrivalCount(), s.GetCookielessCount(), c.arrivals, c.cookieless)
			}
			if got := s.GetCountingStartTime(); s.HasCountingStartTime() == c.counting.IsZero() || s.HasCountingStartTime() && !got.AsTime().Equal(c.counting) {
				t.Errorf("new people count from %v on, want %v", got, c.counting)
			}
			if s.HasNeededArrivalCount() != (c.needed > 0) || s.GetNeededArrivalCount() != c.needed {
				t.Errorf("it takes %v, want %d", s, c.needed)
			}
			if got := s.GetExpectedTime(); s.HasExpectedTime() == c.expected.IsZero() || s.HasExpectedTime() && !got.AsTime().Round(time.Minute).Equal(c.expected) {
				t.Errorf("they will have come at %v, want %v", got, c.expected)
			}
		})
	}
}

// What most of those who reach a goal did before is a step on the way there, once enough people reached it. Two goals can have the
// same event, and then they share a search.
func TestStepsToAGoal(t *testing.T) {
	var events []testutil.Event
	come := func(n int, did ...string) {
		for range n {
			who, came := strconv.Itoa(len(events)), at(280, 0, len(events))
			events = append(events, sees(who, came, "/"))
			for i, kind := range did {
				events = append(events, acts(who, came.Add(time.Duration(i+1)*time.Second), kind))
			}
		}
	}
	come(9, "search", "signup") // one too few
	come(5, "search", "film_watched", "purchase")
	come(4, "search", "song_played", "purchase")
	come(1, "search", "purchase")
	come(5, "film_watched")
	come(6, "song_played")
	l := newLab(t, events...)
	l.exec(t, "update projects set create_time = $1", at(1, 0, 0))
	pay, _, buy := l.goal(t, "Pay", "purchase"), l.goal(t, "Sign up", "signup"), l.goal(t, "Buy", "purchase")
	if err := l.searchPass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	all, err := l.Searches(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	want := []*ideasv1.Outcome{comesBack(), reaches(does("purchase")), reaches(does("signup"))}
	if !slices.EqualFunc(all, want, func(s *ideasv1.Search, o *ideasv1.Outcome) bool { return proto.Equal(s.GetOutcome(), o) }) || all[1].GetOutcomeGoalId() != pay {
		t.Errorf("searches = %v, want those for %v, the second for goal %q", all, want, pay)
	}
	both := []string{pay, buy}
	for kind, want := range map[string][]string{"search": both, "film_watched": both, "song_played": nil} {
		if got := l.create(t, does(kind), comesBack()).GetStepToGoalIds(); !slices.Equal(got, want) {
			t.Errorf("%s is a step to %q, want %q", kind, got, want)
		}
	}
}

// Two searches for the same can run at once, when a run has lost its lock. The one that is stored first stays, and so does what
// somebody wrote down meanwhile.
func TestASearchBesideAnotherOne(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	meanwhile := func(do func()) {
		l.before = func() error {
			l.before = nil
			do()
			return nil
		}
	}
	var first *ideasv1.Search
	meanwhile(func() {
		l.searches(t, lastNight.Add(time.Hour), signup)
		first = l.searched(t, signup)
	})
	l.searches(t, lastNight, signup)
	if got := l.searched(t, signup); len(got.GetFinds()) != 2 || !proto.Equal(got, first) {
		t.Errorf("stored %v, want the search that was done first: %v", got, first)
	}

	var own *ideasv1.Idea
	meanwhile(func() { own = l.create(t, does("invite_sent"), signup) })
	l.searches(t, lastNight.Add(7*day), signup)
	l.check(t, l.project, own)
	if got := kinds(l.searched(t, signup).GetFinds()); !slices.Equal(got, []string{"search"}) {
		t.Errorf("pug tried %q, want only what nobody has as an idea", got)
	}

	// Nor does a search take a test back to an older one, when somebody tested what it tries and then deleted it.
	tested := lastNight.Add(14*day + time.Hour)
	meanwhile(func() {
		searching := l.create(t, does("search"), signup)
		if _, err := l.Test(t.Context(), l.project, "", searching.GetId(), tested); err != nil {
			t.Fatal(err)
		}
		l.delete(t, searching)
	})
	l.searches(t, lastNight.Add(14*day), signup)
	if got := l.searched(t, signup).GetFinds(); len(got) != 0 {
		t.Errorf("pug tried %v, want nothing of what somebody knows more about", got)
	}
	if n := l.count(t, "select count(*) from ideas where event is null and test_time = $1", tested); n != 1 {
		t.Error("the later test of what somebody deleted is gone")
	}
}

// What the project has as an idea has its test every night, so a search reads only who came and what they did, and no more about it.
func TestASearchLeavesTheProjectsIdeas(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.create(t, does("invite_sent"), signup)
	l.create(t, does("search"), signup)
	l.searches(t, lastNight, signup)
	if len(l.asked) != 2 {
		t.Errorf("it asked for %q, want only who came and what they did", l.asked)
	}
}

// A week later each is tried again, by what the last test said, and whoever came since counts apart. So is what somebody took up
// and deleted meanwhile, though its name is gone.
func TestTheNextSearch(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	first := lastNight.Add(-7 * day)
	l.searches(t, first, signup)
	before := l.searched(t, signup)
	l.delete(t, l.create(t, does("search"), signup))
	insert(t, l.ch, l.project, visitors("new", 300, at(283, 3, 0))) // enough of them for an answer of their own, three months on
	l.searches(t, at(383, 3, 30), signup)
	for kind, want := range map[string]ideasv1.Verdict{
		"invite_sent": ideasv1.Verdict_VERDICT_HOLDS_UP, "search": ideasv1.Verdict_VERDICT_OTHER_WAY,
	} {
		was, is := find(t, before, kind), find(t, l.searched(t, signup), kind)
		if is.GetId() != was.GetId() || !proto.Equal(is.GetCreateTime(), was.GetCreateTime()) {
			t.Errorf("found %v, want the same as before: %v", is, was)
		}
		if got := l.whole(t, is).GetTest(); !got.HasEarlierComparison() || got.GetVerdict() != want {
			t.Errorf("the test of %s is %v, want %v, by those who came since it was first tried", kind, got, want)
		}
	}
}

// Two names for the same people are one, and the one that was tried first stays. Else what pug found would be gone as soon as a few
// people more do it under the other name.
func TestAFindKeepsItsName(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight.Add(-7*day), signup)
	var events []testutil.Event
	for i := range 500 {
		if invites, _ := behaves(i); invites || i < 10 { // six of whom only search
			events = append(events, acts(fmt.Sprint("v", i), at(126, 2, 2).Add(time.Duration(i)*8*time.Hour), "friend_invited"))
		}
	}
	insert(t, l.ch, l.project, events)
	l.searches(t, lastNight, signup)
	if got := kinds(l.searched(t, signup).GetFinds()); !slices.Equal(got, []string{"search", "invite_sent"}) {
		t.Errorf("tried %q, want each under the name it had", got)
	}
}

// What was tried counts for good: each new thing needs as many more people as if all had been tried at once.
func TestWhatEachFindCountsAs(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.create(t, does("tour_taken"), signup)
	l.delete(t, l.create(t, does("help_opened"), signup)) // what nobody does, so no search tries it again
	l.searches(t, lastNight.Add(-7*day), signup)
	// Something that 120 people did that week.
	insert(t, l.ch, l.project, doing("film", 120, at(284, 2, 0), "film_watched"))
	l.searches(t, lastNight, signup)
	got := map[string]int{}
	for _, f := range l.searched(t, signup).GetFinds() {
		got[f.GetEvent().GetKind()] = l.count(t, "select tried_count from ideas where id = $1", f.GetId())
	}
	want := map[string]int{"search": 4, "invite_sent": 4, "film_watched": 5}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("they count as the nth tried: %v, want %v", got, want)
	}
}

// What people stopped doing isn't shown any more. What was known about it stays, for when they do it again.
func TestWhatNobodyDoesAnyMore(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	insert(t, l.ch, l.project, doing("film", 120, at(250, 2, 0), "film_watched"))
	l.searches(t, at(270, 3, 30), signup)
	before := l.whole(t, find(t, l.searched(t, signup), "film_watched"))
	l.searches(t, lastNight, signup)
	if got := kinds(l.searched(t, signup).GetFinds()); !slices.Equal(got, []string{"search", "invite_sent"}) {
		t.Errorf("tried %q, want only what somebody did in the last 30 days", got)
	}
	if got := l.whole(t, before); !proto.Equal(got, before) {
		t.Errorf("the film is now %v, want it as it was: %v", got, before)
	}
}

// A search that can't read something stores nothing, so the one before stays whole.
func TestASearchThatFails(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight.Add(-7*day), signup)
	before := l.searched(t, signup)
	unread := errors.New("no answer")
	for n := 1; n <= 4; n++ { // the count, what they did, and the two queries of a test
		l.failFrom(n, unread)
		if err := l.search(t.Context(), l.project, signup, lastNight.Add(time.Duration(n)*time.Minute)); !errors.Is(err, unread) {
			t.Errorf("without query %d the search = %v, want %v", n, err, unread)
		}
		if after := l.searched(t, signup); !proto.Equal(after, before) {
			t.Errorf("without query %d the search left %v, want %v", n, after, before)
		}
	}
}
