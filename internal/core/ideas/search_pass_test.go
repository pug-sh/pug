package ideas

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/insights"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
)

// searchPass is SearchPass, without whether the job works.
func (l *lab) searchPass(ctx context.Context, now time.Time) error {
	_, err := l.SearchPass(ctx, now)
	return err
}

// looked is which searches a pass ran, by project, each as its outcome's event or "back", in the order they ran.
func (l *lab) looked(t *testing.T, now time.Time) []string {
	t.Helper()
	before := len(l.about)
	if err := l.searchPass(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var out []string
	outcome := " goal"
	for i, what := range l.asked[before:] {
		switch what {
		case "ideas first visitors": // only coming back asks when people began to count
			outcome = " back"
		case "what people did": // once in each search
			out = append(out, l.about[before+i]+outcome)
			outcome = " goal"
		}
	}
	return out
}

// live makes a project as old as the events of these tests, since none is searched on the day it was made.
func (s *store) live(t *testing.T, zone string) string {
	t.Helper()
	id := xid.New().String()
	s.exec(t, "insert into projects (id, org_id, display_name, reporting_timezone, create_time) select $1, id, $2, $3, $4 from orgs",
		id, id, zone, at(1, 0, 0)) // the one org of these tests
	return id
}

// Each outcome has its search once a week, in the first run after its project's midnight: coming back in every project, and each of
// its goals.
func TestSearchPassSearchesOnceAWeek(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	names := map[string]string{l.live(t, "Asia/Kolkata"): "India", l.live(t, "America/Los_Angeles"): "California", l.live(t, ""): "no zone"}
	got := map[string][]string{}
	for hour := range 9 * 24 {
		now := at(290, hour, 40)
		for _, one := range l.looked(t, now) {
			project, outcome, _ := strings.Cut(one, " ")
			got[names[project]] = append(got[names[project]], outcome+now.Format(" 2 15:04"))
		}
	}
	want := map[string][]string{ // the first run ever searches them all
		"India": {"back 15 00:40", "back 21 18:40"}, "California": {"back 15 00:40", "back 21 08:40"}, "no zone": {"back 15 00:40", "back 22 00:40"},
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("their searches were %q, want %q", got, want)
	}
}

// A goal that somebody sets today is searched for in the next run, and no longer once it is gone. Then nothing stays of what was
// tried for it: a filter can name a person.
func TestSearchPassFollowsTheGoals(t *testing.T) {
	l := invited(t)
	l.exec(t, "update projects set create_time = $1", at(1, 0, 0))
	l.exec(t, "delete from projects where id = $1", l.other)
	back := []string{l.project + " back"}
	if got := l.looked(t, lastNight); !slices.Equal(got, back) {
		t.Errorf("without a goal the searches were %q, want %q", got, back)
	}
	goal := l.goal(t, "Sign up", "signup")
	if got, want := l.looked(t, lastNight.Add(time.Hour)), []string{l.project + " goal"}; !slices.Equal(got, want) {
		t.Errorf("with a new goal the searches were %q, want %q", got, want)
	}
	if err := l.ForgetGoals(t.Context()); err != nil { // as every run does, and the goal is still there
		t.Fatal(err)
	}
	if n := len(l.searched(t, reaches(does("signup"))).GetFinds()); n != 2 {
		t.Errorf("found %d things for the goal, want 2", n)
	}
	own := l.create(t, does("invite_sent"), reaches(does("signup")))
	if err := l.goals.Delete(t.Context(), l.project, goal, 1); err != nil {
		t.Fatal(err)
	}
	if all, err := l.Searches(t.Context(), l.project); err != nil || len(all) != 1 {
		t.Errorf("without the goal there are the searches %v, %v, want only the one for coming back", all, err)
	}
	if got := l.looked(t, lastNight.Add(2*time.Hour)); len(got) != 0 {
		t.Errorf("without the goal the searches were %q, want none", got)
	}
	if err := l.ForgetGoals(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := l.count(t, "select count(*) from idea_searches"); n != 1 {
		t.Errorf("%d searches are stored, want only the one for coming back", n)
	}
	// Its finds are gone with it. What the project has as its own idea stays.
	if n := l.count(t, "select count(*) from ideas where delete_time is not null and outcome->'sameDayEvent' is not null"); n != 0 {
		t.Errorf("%d finds for the goal are stored, want none", n)
	}
	l.whole(t, own)
}

// A project whose goals can't be read keeps no other from it, and the job hears of it.
func TestForgetGoalsWhenSomeCantBeRead(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	broken, works := l.live(t, ""), l.live(t, "")
	for _, id := range []string{broken, works} {
		l.exec(t, "insert into idea_searches (project_id, outcome_key, attempt_time) values ($1, 'gone', now())", id)
	}
	l.exec(t, `insert into goals (id, project_id, display_name, event) values ($1, $2, 'Buy', '{"kind": 1}')`, xid.New().String(), broken)
	if err := l.ForgetGoals(t.Context()); err == nil {
		t.Error("ForgetGoals = nil, want an error of the goals that can't be read")
	}
	for id, want := range map[string]int{broken: 1, works: 0} {
		if got := l.count(t, "select count(*) from idea_searches where project_id = $1", id); got != want {
			t.Errorf("%d searches are stored, want %d", got, want)
		}
	}
}

// Who never had a search comes first, then the longest ago, and whom a pass has tried in vain last.
func TestSearchPassTakesTurns(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	names := map[string]string{}
	project := func(name string) string {
		id := l.live(t, "")
		names[id] = name
		return id
	}
	searched := func(id string, at time.Time) {
		if err := l.search(t.Context(), id, comesBack(), at); err != nil {
			t.Fatal(err)
		}
	}
	lastWeek, longAgo, inVain := project("last week"), project("long ago"), project("in vain")
	project("never")
	searched(lastWeek, lastNight.Add(-7*day))
	searched(longAgo, lastNight.Add(-30*day))
	searched(project("this week"), lastNight.Add(-6*day))
	searched(inVain, lastNight.Add(-60*day))
	l.exec(t, "update idea_searches set attempt_time = $2 where project_id = $1", inVain, lastNight.Add(-day))
	var got []string
	for _, one := range l.looked(t, lastNight) {
		id, _, _ := strings.Cut(one, " ")
		got = append(got, names[id])
	}
	if want := []string{"never", "long ago", "last week", "in vain"}; !slices.Equal(got, want) {
		t.Errorf("their turns were %q, want %q", got, want)
	}
	if got := l.count(t, "select count(*) from idea_searches where attempt_time is not null"); got != 0 {
		t.Errorf("%d of them still count as tried in vain, though all of them worked", got)
	}
}

// One that fails keeps what it had, isn't tried again that day, and keeps nobody else from a turn.
func TestSearchPassWhenReadsFail(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	broken, works := l.live(t, ""), l.live(t, "")
	unread := errors.New("no answer")
	l.before = func() error {
		if l.about[len(l.about)-1] == broken {
			return unread
		}
		return nil
	}
	if ok, err := l.SearchPass(t.Context(), lastNight); err != nil || !ok {
		t.Errorf("SearchPass = %t, %v, want that it works", ok, err)
	}
	if got := l.count(t, "select count(*) from idea_searches where project_id = $1 and search_time = $2", works, lastNight); got != 1 {
		t.Error("the other project had no search")
	}
	if got, err := l.Searches(t.Context(), broken); err != nil || len(got) != 0 {
		t.Errorf("the broken one has the searches %v, %v, want none yet", got, err)
	}
	if got := l.looked(t, lastNight.Add(time.Hour)); len(got) != 0 {
		t.Errorf("an hour later the searches were %q, want none", got)
	}
	if ok, err := l.SearchPass(t.Context(), lastNight.Add(day)); ok || err == nil {
		t.Errorf("with nothing but the broken one SearchPass = %t, %v, want an error", ok, err)
	}
}

// A project too big for a query is tried every day, while the others have nothing due for days. The job searches all the same, or the
// page would tell all of them that it doesn't.
func TestSearchPassWithAProjectThatIsTooBig(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	l.live(t, "")
	l.failFrom(1, &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "at a limit"})
	for _, c := range []struct {
		later time.Duration
		works bool
	}{{0, true}, {time.Hour, false}, {day, true}} { // after an hour nothing is due, so nothing is known either
		if ok, err := l.SearchPass(t.Context(), lastNight.Add(c.later)); err != nil || ok != c.works {
			t.Errorf("%v later SearchPass = %t, %v, want %t", c.later, ok, err, c.works)
		}
	}
}

// Most runs have nothing to search, since a week lies between two searches. The job works all the same, or after two days the page
// would say that nobody searches.
func TestSearchPassWithNothingToSearch(t *testing.T) {
	l := newLab(t)
	l.exec(t, "delete from projects")
	if works, err := l.SearchPass(t.Context(), lastNight); err != nil || !works {
		t.Errorf("without a project SearchPass = %t, %v, want that it works", works, err)
	}
	l.live(t, "")
	for _, later := range []time.Duration{0, time.Hour, 5 * day} { // the first one searches
		if works, err := l.SearchPass(t.Context(), lastNight.Add(later)); err != nil || !works {
			t.Errorf("%v later SearchPass = %t, %v, want that it works", later, works, err)
		}
	}
}

// Whatever had a turn when the run began can have lost it by then: somebody deleted the project or gave it another time zone, or a
// run that lost its lock goes on beside this one.
func TestASearchThatLostItsTurn(t *testing.T) {
	l := newLab(t)
	search := func(at time.Time) func(string) {
		return func(id string) {
			if err := l.search(t.Context(), id, comesBack(), at); err != nil {
				t.Fatal(err)
			}
		}
	}
	project := func(set string) func(string) {
		return func(id string) { l.exec(t, "update projects set "+set+" where id = $1", id) }
	}
	begun := func(at time.Time) func(string) {
		return func(id string) {
			search(lastNight.Add(-30 * day))(id)
			l.exec(t, "update idea_searches set attempt_time = $2 where project_id = $1", id, at)
		}
	}
	for _, c := range []struct {
		name      string
		meanwhile func(id string)
		want      error
	}{
		{"nothing happened", func(string) {}, nil},
		{"the project was deleted", project("deletion_time = now()"), ErrNotFound},
		{"it has another time zone", project("reporting_timezone = 'Asia/Tokyo'"), ErrNotFound},
		{"it was searched an hour ago", search(lastNight.Add(-time.Hour)), ErrNotFound},
		{"it was searched a week ago", search(lastNight.Add(-7 * day)), nil},
		{"another run has begun", begun(lastNight.Add(-time.Hour)), ErrNotFound},
		{"another run began yesterday, in vain", begun(lastNight.Add(-day)), nil},
	} {
		id := l.live(t, "")
		c.meanwhile(id)
		before := len(l.asked)
		err := l.attemptSearch(t.Context(), hunt{projectID: id, now: lastNight, outcome: comesBack()})
		if asked := len(l.asked) > before; !errors.Is(err, c.want) || asked != (c.want == nil) {
			t.Errorf("%s: attemptSearch = %v, and it asked ClickHouse: %t, want %v", c.name, err, asked, c.want)
		}
	}
}

// Nothing starts in the last 10 minutes, and what is left has its turn in the next run.
func TestSearchPassStopsInTime(t *testing.T) {
	l := newLab(t)
	ctx, cancel := context.WithTimeout(t.Context(), lastStart-time.Second)
	defer cancel()
	l.exec(t, "update projects set create_time = $1", at(1, 0, 0))
	if ok, err := l.SearchPass(ctx, lastNight); err != nil || ok || len(l.asked) != 0 {
		t.Errorf("SearchPass = %t, %v after %q, want that it starts nothing and says nothing of whether it works", ok, err, l.asked)
	}
}

// Nobody looks at a project on the day it was made: it has no day to look at, and the demo is still being written then.
func TestSearchPassLeavesNewProjects(t *testing.T) {
	l := newLab(t)
	l.exec(t, "update projects set create_time = $1, reporting_timezone = 'Asia/Kolkata'", at(289, 19, 0)) // 0:30 there
	for hour, want := range map[int]int{3: 0, 18: 0, 19: 2} {
		if got := l.looked(t, at(290, hour, 0)); len(got) != want {
			t.Errorf("at %d:00 the searches were %q, want %d", hour, got, want)
		}
	}
}

// What no search tried for a year is forgotten, or a site with new pages every week would keep them all.
func TestSearchForgets(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.searches(t, lastNight, comesBack(), signup)
	deleted := l.create(t, does("search"), signup)
	l.delete(t, deleted)
	l.searches(t, lastNight.Add(time.Hour), signup) // which finds that one again
	rows := func(where string) int { return l.count(t, "select count(*) from ideas where "+where) }
	const signingUp = "outcome->'sameDayEvent' is not null"
	if rows(signingUp) != 2 || rows("outcome->'secondWeekReturn' is not null") != 3 {
		t.Fatal("the searches didn't find what this test is about")
	}
	l.exec(t, "update ideas set search_time = $1 where event->>'kind' in ('search', 'invite_sent')", lastNight.Add(-366*day))
	l.exec(t, "update ideas set event = '{\"kind\": \"old\"}', event_key = '\\x01' where event->>'kind' = 'invite_sent' and "+signingUp)
	l.exec(t, "update ideas set event = '{\"kind\": \"gone\"}', event_key = '\\x02' where id = $1", deleted.GetId())
	l.searches(t, lastNight.Add(2*time.Hour), signup)
	if got := rows("event->>'kind' = 'old'"); got != 0 {
		t.Errorf("%d finds that no search tried for a year are left", got)
	}
	if got := rows("id = '" + deleted.GetId() + "' and event is null and outcome is null and not found"); got != 1 {
		t.Error("of what somebody deleted, more is left than that it was tried, or nothing at all")
	}
	// Those for another outcome have their own search.
	if got := rows("outcome->'secondWeekReturn' is not null"); got != 3 {
		t.Errorf("%d finds for coming back are left, want all 3", got)
	}
}
