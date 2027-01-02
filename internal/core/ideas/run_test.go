package ideas

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// lab is a store whose ideas are tested on events in ClickHouse. asked are its queries so far, about their projects, and args
// those of the last one. before is called ahead of each, and an error it returns is the query's.
type lab struct {
	*store
	ch     driver.Conn
	real   reader
	asked  []string
	about  []string
	args   []any
	before func() error
}

func newLab(t *testing.T, events ...testutil.Event) *lab {
	l := &lab{store: newStore(t), ch: newClickHouse(t)}
	l.real, l.Service.ch = insights.NewExecutor(l.ch), l
	insert(t, l.ch, l.project, events)
	return l
}

func (l *lab) EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	l.asked, l.about, l.args = append(l.asked, what), append(l.about, projectID), args
	if l.before != nil {
		if err := l.before(); err != nil {
			return err
		}
	}
	return l.real.EachRow(ctx, what, projectID, sql, args, scan)
}

// failFrom fails every query from the nth on, counted from now.
func (l *lab) failFrom(n int, err error) {
	from := len(l.asked) + n
	l.before = func() error {
		if len(l.asked) >= from {
			return err
		}
		return nil
	}
}

// failOnly fails the nth query, counted from now, and no other one, so that whatever goes on without its answer shows.
func (l *lab) failOnly(n int, err error) {
	at := len(l.asked) + n
	l.before = func() error {
		if len(l.asked) == at {
			return err
		}
		return nil
	}
}

// tested is an idea's test, as it is listed.
func (l *lab) tested(t *testing.T, idea *ideasv1.Idea) *ideasv1.IdeaTest {
	t.Helper()
	saved, err := l.List(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range saved {
		if s.GetId() == idea.GetId() {
			return s.GetTest()
		}
	}
	t.Fatalf("%v isn't listed", idea)
	return nil
}

// together tests all of the project's ideas about an outcome at once.
func (l *lab) together(t *testing.T, outcome *ideasv1.Outcome, now time.Time) []*trial {
	t.Helper()
	saved, err := l.saved(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	var trials []*trial
	for _, idea := range saved {
		if proto.Equal(idea.GetOutcome(), outcome) {
			trials = append(trials, &trial{stored: idea})
		}
	}
	l.testAlike(t.Context(), l.project, trials, now)
	return trials
}

// numbers are those of a test that are counted: who came, who of them stayed, and who invited a friend.
type numbers struct{ came, stayed, invited int64 }

// among counts visitors from the ith on and before the nth.
func among(i, n int) numbers {
	var out numbers
	for ; i < n; i++ {
		invites, stays := behaves(i)
		out.came++
		if stays {
			out.stayed++
		}
		if invites {
			out.invited++
		}
	}
	return out
}

func (n numbers) and(o numbers) numbers {
	return numbers{n.came + o.came, n.stayed + o.stayed, n.invited + o.invited}
}

// lastNight is when the ideas are tested. The 90 days before it begin on at(200) and end at midnight.
var lastNight = at(290, 3, 30)

func TestTestingIdeas(t *testing.T) {
	l := newLab(t, append(visitors("v", 430, at(150, 2, 0)),
		sees("cookieless-a", at(210, 9, 0), "/"), sees("cookieless-b", at(280, 9, 0), "/"))...)
	invite, signup := does("invite_sent"), reaches(does("signup"))
	goal, err := l.goals.Create(t.Context(), l.project, "Invite", invite)
	if err != nil {
		t.Fatal(err)
	}
	back := l.create(t, invite, comesBack())
	l.exec(t, "update ideas set create_time = $2 where id = $1", back.GetId(), at(230, 0, 0))
	signsUp, search := l.create(t, invite, signup), l.create(t, does("search"), signup)

	for _, one := range append(l.together(t, signup, lastNight), l.together(t, comesBack(), lastNight)...) {
		if one.err != nil {
			t.Fatal(one.err)
		}
	}
	want := []string{
		"ideas count", "ideas arrivals", // both ideas about signing up
		"ideas first visitors", "ideas count", "ideas cookieless count", "ideas arrivals",
	}
	if !slices.Equal(l.asked, want) {
		t.Errorf("the queries were %q, want %q", l.asked, want)
	}

	visits, people, later := among(150, 420), among(150, 378), among(240, 378)
	for _, c := range []struct {
		name        string
		idea        *ideasv1.Idea
		verdict     ideasv1.Verdict
		of          numbers
		cookieless  int64
		did, before int64 // how many did it, and how many of them before it was written down
		counting    *timestamppb.Timestamp
	}{
		{"signs up", signsUp, ideasv1.Verdict_VERDICT_HOLDS_UP, numbers{visits.came + 2, visits.stayed, 0}, 2, visits.invited, 0, nil},
		{"searches", search, ideasv1.Verdict_VERDICT_OTHER_WAY, numbers{visits.came + 2, visits.stayed, 0}, 2, visits.came - visits.invited, 0, nil},
		{"comes back", back, ideasv1.Verdict_VERDICT_HOLDS_UP, people, 1, later.invited, people.invited - later.invited, timestamppb.New(at(179, 10, 0))},
	} {
		test := l.tested(t, c.idea)
		if test.GetVerdict() != c.verdict || !test.GetTestTime().AsTime().Equal(lastNight) || test.GetComparison().GetDidCount() != c.did {
			t.Errorf("%s: %v at %v, of %d, want %v at %v, of %d", c.name, test.GetVerdict(), test.GetTestTime().AsTime(),
				test.GetComparison().GetDidCount(), c.verdict, lastNight, c.did)
		}
		if test.GetArrivalCount() != c.of.came || test.GetReachedCount() != c.of.stayed || test.GetCookielessCount() != c.cookieless ||
			!test.GetFirstArrivalTime().AsTime().Equal(at(200, 2, 0)) || !proto.Equal(test.GetCountingStartTime(), c.counting) {
			t.Errorf("%s: %v, want %d of %d from %v on, %d without cookies, counted from %v", c.name, test, c.of.stayed, c.of.came,
				at(200, 2, 0), c.cookieless, c.counting)
		}
		if test.GetEarlierComparison().GetDidCount() != c.before || test.HasEarlierComparison() != (c.before > 0) {
			t.Errorf("%s: earlier_comparison = %v, want that of %d", c.name, test.GetEarlierComparison(), c.before)
		}
	}

	// Asking again gives the idea as it is listed.
	got, err := l.Test(t.Context(), l.project, "", signsUp.GetId(), lastNight)
	if err != nil || got.GetGoalId() != goal.ID {
		t.Fatalf("Test = %v, %v, want an idea that is goal %q", got, err, goal.ID)
	}
	if listed, err := l.List(t.Context(), l.project); err != nil || !proto.Equal(got, listed[1]) {
		t.Errorf("Test = %v, want it as it is listed: %v, %v", got, listed, err)
	}
}

// Whoever gets an error has to know that nothing was stored, so the goals that an answer names are read before the test.
func TestATestThatIsStoredIsTold(t *testing.T) {
	l := newLab(t, visitors("v", 270, at(200, 2, 0))...)
	invite := does("invite_sent")
	goal, err := l.goals.Create(t.Context(), l.project, "Invite", invite)
	if err != nil {
		t.Fatal(err)
	}
	idea := l.create(t, invite, reaches(does("signup")))
	l.before = func() error {
		if len(l.asked) == 2 { // the last query
			l.exec(t, "alter table goals rename to no_goals")
		}
		return nil
	}
	got, err := l.Test(t.Context(), l.project, "", idea.GetId(), lastNight)
	if err != nil || got.GetGoalId() != goal.ID || got.GetTest().GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP {
		t.Fatalf("Test = %v, %v, want a goal that holds up", got, err)
	}
	if _, err := l.Test(t.Context(), l.project, "", idea.GetId(), lastNight.Add(day)); err == nil {
		t.Error("Test answered without the goals")
	}
	l.exec(t, "alter table no_goals rename to goals")
	if test := l.tested(t, idea); !proto.Equal(test, got.GetTest()) || len(l.asked) != 2 {
		t.Errorf("test = %v after the queries %q, want still %v", test, l.asked, got.GetTest())
	}
}

// Most ideas get their answer from the last 90 days. A year takes four times as long to read.
func TestTestingWithAYear(t *testing.T) {
	l := newLab(t, append(visitors("old", 200, at(60, 2, 0)), visitors("new", 30, at(205, 2, 0))...)...)
	back := l.create(t, does("invite_sent"), comesBack())
	signsUp := l.create(t, does("invite_sent"), reaches(does("signup")))
	for _, c := range []struct {
		idea  *ideasv1.Idea
		reads int
		of    numbers
		first time.Time
	}{
		// Everybody looks new in a project's first 28 days, so only those after them count.
		{back, 7, among(86, 200).and(among(0, 30)), at(88, 18, 0)},
		{signsUp, 4, among(0, 200).and(among(0, 30)), at(60, 2, 0)},
	} {
		l.asked = nil
		got, err := l.Test(t.Context(), l.project, "", c.idea.GetId(), lastNight)
		if err != nil {
			t.Fatal(err)
		}
		test := got.GetTest()
		if test.GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP || test.GetComparison().GetDidCount() != c.of.invited {
			t.Errorf("%v of %d, want it to hold up of %d", test.GetVerdict(), test.GetComparison().GetDidCount(), c.of.invited)
		}
		if test.GetArrivalCount() != c.of.came || test.GetReachedCount() != c.of.stayed || !test.GetFirstArrivalTime().AsTime().Equal(c.first) {
			t.Errorf("%d of %d from %v on, want %d of %d from %v on", test.GetReachedCount(), test.GetArrivalCount(),
				test.GetFirstArrivalTime().AsTime(), c.of.stayed, c.of.came, c.first)
		}
		if len(l.asked) != c.reads {
			t.Errorf("the queries were %q, want %d", l.asked, c.reads)
		}
	}
}

// The days are the project's own, from its midnight 90 days ago to its last one, also when its clocks changed in between.
func TestTestingByTheProjectsDays(t *testing.T) {
	logs := logged(t)
	l := newLab(t, append(visitors("v", 430, at(150, 2, 0)), sees("early", at(200, 4, 30), "/"))...)
	signsUp, back := l.create(t, does("invite_sent"), reaches(does("signup"))), l.create(t, does("invite_sent"), comesBack())
	for i, c := range []struct {
		zone  string
		idea  *ideasv1.Idea
		first time.Time
		came  int64
	}{
		{"", signsUp, at(200, 2, 0), 271},
		{"Asia/Kolkata", signsUp, at(201, 2, 0), 270},      // from 18:30 on
		{"America/New_York", signsUp, at(200, 4, 30), 271}, // from 4:00, until 5:00
		{"Asia/Kolkata", back, at(201, 2, 0), 228},
		{"Mars/Olympus_Mons", signsUp, at(200, 2, 0), 271}, // as in UTC
	} {
		got, err := l.Test(t.Context(), l.project, c.zone, c.idea.GetId(), at(290, 19, i)) // half past midnight in India
		if err != nil {
			t.Fatal(err)
		}
		if test := got.GetTest(); !test.GetFirstArrivalTime().AsTime().Equal(c.first) || test.GetArrivalCount() != c.came {
			t.Errorf("in %q, %d came from %v on, want %d from %v on", c.zone, test.GetArrivalCount(), test.GetFirstArrivalTime().AsTime(), c.came, c.first)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), l.project) {
		t.Errorf("%d warnings, want one about the project whose zone nobody knows: %s", n, logs)
	}
}

// A test counts whole days. So in a project's first weeks nobody counts for coming back until the day that ObstacleTo names,
// and on that day somebody does at any hour.
func TestTestingInTheFirstWeeks(t *testing.T) {
	l := newLab(t, visitors("v", 140, at(2, 1, 0))...) // they count from March 30, 9:00 on
	back, first := l.create(t, does("invite_sent"), comesBack()), at(45, 0, 0)
	for now := at(43, 0, 0); now.Before(at(46, 0, 0)); now = now.Add(8 * time.Hour) {
		got, err := l.Test(t.Context(), l.project, "", back.GetId(), now)
		if err != nil {
			t.Fatal(err)
		}
		came := got.GetTest().GetArrivalCount()
		obstacle, until := ObstacleTo(got)
		if now.Before(first) {
			if came != 0 || obstacle != TooNew || !midnight(until, 0).Equal(first) {
				t.Errorf("at %v, %d count, and ObstacleTo = %v until %v, want nobody, and %v until some hour of %v", now, came, obstacle, until, TooNew, first)
			}
		} else if came == 0 || obstacle != NoObstacle {
			t.Errorf("at %v, %d count, and ObstacleTo = %v until %v, want somebody, and none", now, came, obstacle, until)
		}
	}
}

func TestWhatATestAsks(t *testing.T) {
	idea := about(nil, does("invite_sent"), does("invite_sent"))[1]
	idea.SetCreateTime(timestamppb.New(at(10, 9, 0)))
	if got, want := (&trial{stored: idea}).asks(3), (asked{idea: 3, tries: 2, comesBack: true, written: at(10, 9, 0)}); got != want {
		t.Errorf("the first test asks %+v, want %+v", got, want)
	}
	if got, want := (&trial{stored: idea, byPug: true}).asks(0), (asked{tries: 2, again: true, comesBack: true, written: at(10, 9, 0)}); got != want {
		t.Errorf("a search asks %+v, want %+v", got, want)
	}
	idea.SetOutcome(reaches(does("signup")))
	idea.SetTest(&ideasv1.IdeaTest{})
	if got, want := (&trial{stored: idea}).asks(0), (asked{tries: 2, again: true, written: at(10, 9, 0)}); got != want {
		t.Errorf("the next one asks %+v, want %+v", got, want)
	}
}

func TestTestingWhenReadsFail(t *testing.T) {
	l := newLab(t, append(visitors("old", 200, at(60, 2, 0)), visitors("new", 30, at(205, 2, 0))...)...)
	back := l.create(t, does("invite_sent"), comesBack())
	slow := &insights.LimitError{Message: "too slow"}

	// The year is the second look, and the first one's test is better than none.
	l.failFrom(5, slow)
	got, err := l.Test(t.Context(), l.project, "", back.GetId(), lastNight)
	if err != nil {
		t.Fatalf("Test = %v, want what the 90 days say", err)
	}
	if test := got.GetTest(); test.GetVerdict() != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE || test.GetArrivalCount() != 30 || test.GetComparison().GetDidCount() != 10 {
		t.Errorf("test = %v, want one of the 30 people of the 90 days", test)
	}

	// Without a first look there is nothing to go by.
	before := l.tested(t, back)
	for n := 1; n <= 4; n++ {
		l.failFrom(n, slow)
		if _, err := l.Test(t.Context(), l.project, "", back.GetId(), lastNight.Add(day)); !errors.Is(err, slow) {
			t.Errorf("with query %d failing, Test = %v, want %v", n, err, slow)
		}
	}
	if after := l.tested(t, back); !proto.Equal(after, before) {
		t.Errorf("test = %v, want the one before: %v", after, before)
	}

	// Ideas that are read together fail together.
	l.create(t, does("search"), comesBack())
	for n := range 2 {
		l.failFrom(1+n, slow)
		both := l.together(t, comesBack(), lastNight.Add(day))
		if len(both) != 2 || !errors.Is(both[0].err, slow) || !errors.Is(both[1].err, slow) {
			t.Errorf("with query %d failing, the two ideas = %v, want both to fail", 1+n, both)
		}
	}
}

// Two servers and the nightly job can test one idea at the same time. Each would take its own test for the first.
func TestAnotherTestMeanwhile(t *testing.T) {
	l := newLab(t, visitors("v", 30, at(205, 2, 0))...)
	back := l.create(t, does("invite_sent"), comesBack())
	other := NewService(l.pg, l.real, l.goals)
	l.before = func() error {
		l.before = nil
		_, err := other.Test(t.Context(), l.project, "", back.GetId(), lastNight)
		return err
	}
	got, err := l.Test(t.Context(), l.project, "", back.GetId(), lastNight.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if test := got.GetTest(); !test.GetTestTime().AsTime().Equal(lastNight) || !proto.Equal(test, l.tested(t, back)) {
		t.Errorf("test = %v, want the one of %v, which was stored first", test, lastNight)
	}

	// A request can wait before it reads the idea, and find a test there that is newer than its own time.
	newer, err := other.Test(t.Context(), l.project, "", back.GetId(), lastNight.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got, err = l.Test(t.Context(), l.project, "", back.GetId(), lastNight.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if test := got.GetTest(); !proto.Equal(test, newer.GetTest()) || !proto.Equal(test, l.tested(t, back)) {
		t.Errorf("test = %v, want the newer one: %v", test, newer.GetTest())
	}
}

func TestAYearInWhichNobodyCame(t *testing.T) {
	l := newLab(t, append(visitors("old", 200, at(60, 2, 0)), visitors("new", 30, at(205, 2, 0))...)...)
	back := l.create(t, does("invite_sent"), comesBack())
	test := func(at time.Time) *ideasv1.IdeaTest {
		t.Helper()
		got, err := l.Test(t.Context(), l.project, "", back.GetId(), at)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetTest()
	}
	first := test(lastNight)
	// Nobody is no answer, so the last one stays, with its numbers.
	later := lastNight.Add(400 * day)
	l.asked = nil
	got := test(later)
	if got.GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP || !proto.Equal(got.GetComparison(), first.GetComparison()) ||
		!proto.Equal(got.GetComparisonTime(), first.GetComparisonTime()) || !got.GetTestTime().AsTime().Equal(later) || got.GetArrivalCount() != 0 {
		t.Errorf("a year later = %v, want the verdict and numbers of %v, and nobody", got, first)
	}
	if want := []string{"ideas first visitors", "ideas count", "ideas cookieless count"}; !slices.Equal(l.asked, want) {
		t.Errorf("the queries were %q, want %q, and none about a year in which nobody came", l.asked, want)
	}
}

func TestTestingIdeasThatAreGone(t *testing.T) {
	l := newLab(t, visitors("v", 30, at(205, 2, 0))...)
	back := l.create(t, does("invite_sent"), comesBack())
	if _, err := l.Test(t.Context(), l.other, "", back.GetId(), lastNight); !errors.Is(err, ErrNotFound) {
		t.Errorf("another project's idea: %v, want ErrNotFound", err)
	}
	// Deleted while it is tested.
	l.before = func() error { l.before = nil; return l.Delete(t.Context(), l.project, back.GetId()) }
	if _, err := l.Test(t.Context(), l.project, "", back.GetId(), lastNight); !errors.Is(err, ErrNotFound) {
		t.Errorf("an idea deleted meanwhile: %v, want ErrNotFound", err)
	}
	var tested bool
	if err := l.pg.QueryRow(t.Context(), "select test_time is not null from ideas where id = $1", back.GetId()).Scan(&tested); err != nil || tested {
		t.Errorf("the deleted idea was tested: %t, %v", tested, err)
	}
	if _, err := l.Test(t.Context(), l.project, "", back.GetId(), lastNight); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted idea: %v, want ErrNotFound", err)
	}
}

// slowly counts itself in n, and finds a second later the how manyeth it was. It ends with ctx.
func slowly(ctx context.Context, n *atomic.Int32) func() (int32, error) {
	return func() (int32, error) {
		nth := n.Add(1)
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Second):
			return nth, nil
		}
	}
}

func TestOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r runs[int32]
		var n atomic.Int32
		var asking sync.WaitGroup
		var found [4]int32
		for i, key := range []string{"a", "a", "a", "b"} {
			asking.Go(func() {
				var err error
				if found[i], err = r.once(t.Context(), key, slowly(t.Context(), &n)); err != nil {
					t.Errorf("once(%q) = %v", key, err)
				}
			})
		}
		asking.Wait()
		if n.Load() != 2 || found[0] == 0 || found[1] != found[0] || found[2] != found[0] || found[0]+found[3] != 3 {
			t.Errorf("%d runs found %v, want one for each key, and that all who asked get what theirs found", n.Load(), found)
		}
		if nth, err := r.once(t.Context(), "a", slowly(t.Context(), &n)); err != nil || nth != 3 {
			t.Errorf("once again = %d, %v, want a new run, the third", nth, err)
		}
		fails := errors.New("too slow")
		for range 2 {
			asking.Go(func() {
				if _, err := r.once(t.Context(), "a", func() (int32, error) { time.Sleep(time.Second); return n.Add(1), fails }); !errors.Is(err, fails) {
					t.Errorf("once = %v, want %v", err, fails)
				}
			})
		}
		asking.Wait()
		if n.Load() != 4 {
			t.Errorf("%d runs, want one more for the two that failed together", n.Load())
		}
	})
}

// A run ends with the request that started it, or with a panic in it. Whoever waited starts another.
func TestOnceOutlivesWhomItWaitedFor(t *testing.T) {
	for name, ends := range map[string]func(ctx context.Context, n *atomic.Int32) (int32, error){
		"its request ends": func(ctx context.Context, n *atomic.Int32) (int32, error) { return slowly(ctx, n)() },
		"it panics": func(_ context.Context, n *atomic.Int32) (int32, error) {
			n.Add(1)
			time.Sleep(time.Second)
			panic("a bug")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var r runs[int32]
				var n atomic.Int32
				first, leave := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer leave()
				var asking sync.WaitGroup
				asking.Go(func() {
					defer func() { _ = recover() }()
					if _, err := r.once(first, "a", func() (int32, error) { return ends(first, &n) }); !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("the request that left = %v, want its deadline", err)
					}
				})
				synctest.Wait()
				if nth, err := r.once(t.Context(), "a", slowly(t.Context(), &n)); err != nil || nth != 2 {
					t.Errorf("the request that stayed = %d, %v, want a run of its own, the second", nth, err)
				}
				asking.Wait()
			})
		})
	}
}

// Whoever waits for another's run can still leave.
func TestOnceStopsWaitingWithItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r runs[int32]
		var n atomic.Int32
		var asking sync.WaitGroup
		asking.Go(func() {
			if _, err := r.once(t.Context(), "a", slowly(t.Context(), &n)); err != nil {
				t.Errorf("the request that stayed = %v", err)
			}
		})
		synctest.Wait()
		asked := time.Now()
		brief, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if _, err := r.once(brief, "a", slowly(brief, &n)); !errors.Is(err, context.DeadlineExceeded) || time.Since(asked) != 300*time.Millisecond {
			t.Errorf("the request that left = %v after %v, want its deadline after 300ms", err, time.Since(asked))
		}
		asking.Wait()
		if n.Load() != 1 {
			t.Errorf("%d runs, want one", n.Load())
		}
	})
}
