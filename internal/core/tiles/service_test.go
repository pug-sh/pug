package tiles

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const took = 10 * time.Second

// ran is one query the cron ran.
type ran struct {
	kind    string // the event its tile counts
	at      time.Duration
	threads int
}

// fakeInsights stands in for the insights service: each query takes 10 s of the test's clock,
// and stores its answer unless outcomes has something else for the event its tile counts.
type fakeInsights struct {
	env      *env
	cores    int
	down     error // ClickHouse can't be reached
	outcomes map[string]coreinsights.Outcome
	during   func() // what happens while a query runs
	ran      []ran
}

func (f *fakeInsights) Cores(context.Context) (int, error) { return f.cores, f.down }

func (f *fakeInsights) Refresh(ctx context.Context, projectID string, req *insightsv1.QueryRequest, threads int, now time.Time) (coreinsights.Outcome, time.Duration, error) {
	if stop, ok := ctx.Deadline(); !ok || time.Until(stop) > queryFor {
		f.env.t.Errorf("a query may run until %s, want at most %s", stop, queryFor)
	}
	kind := req.GetSpec().GetEvents()[0].GetEvent().GetKind()
	outcome := f.outcomes[kind]
	if outcome == coreinsights.OutcomeBusy {
		return outcome, 0, nil
	}
	f.ran = append(f.ran, ran{kind: kind, at: now.Sub(start), threads: threads})
	f.env.at = f.env.at.Add(took)
	if f.during != nil {
		f.during()
	}
	if f.down != nil {
		return coreinsights.OutcomeFailed, took, nil
	}
	if ctx.Err() != nil {
		return coreinsights.OutcomeCutOff, took, nil
	}
	q, _ := tilecache.NewQuestion(projectID, req, now)
	var err error
	switch outcome {
	case coreinsights.OutcomeStored:
		err = f.env.answer(q, now)
	case coreinsights.OutcomeFast, coreinsights.OutcomeTooBig:
		err = f.env.store.Drop(f.env.t.Context(), q)
	case coreinsights.OutcomeBusy, coreinsights.OutcomeFailed, coreinsights.OutcomeCutOff, coreinsights.OutcomeErased:
	}
	return outcome, took, err
}

// sleep moves the test's clock.
func (e *env) sleep(ctx context.Context, d time.Duration) error {
	e.at = e.at.Add(max(0, d))
	return ctx.Err()
}

// answer stores an answer to q that was made at made.
func (e *env) answer(q tilecache.Question, made time.Time) error {
	_, err := e.store.Put(e.t.Context(), q, "", insightsv1.QueryResponse_builder{
		Trends: &insightsv1.TrendsResult{}, ComputedAt: timestamppb.New(made),
	}.Build(), false, e.at)
	return err
}

// warmBoard saves a board with a tile for each of kinds, all slow and without an answer, the
// first one viewed last.
func (e *env) warmBoard(kinds ...string) (projectID string, questions []tilecache.Question) {
	e.t.Helper()
	projectID = e.project()
	specs := make([]*insightsv1.InsightQuerySpec, len(kinds))
	for i, kind := range kinds {
		specs[i] = trends(kind)
	}
	_, specs = e.board(projectID, last30, 0, specs...)
	for i, spec := range specs {
		q, _ := e.app(projectID, spec, 30, day, e.at)
		e.view(q, e.at.Add(-time.Duration(i)*time.Minute))
		questions = append(questions, q)
	}
	return projectID, questions
}

func (e *env) pass() {
	e.t.Helper()
	e.must(e.svc.Pass(e.t.Context()))
}

// wantRan checks which queries ran since the last check, in order.
func (e *env) wantRan(kinds ...string) {
	e.t.Helper()
	var got []string
	for _, r := range e.insights.ran {
		got = append(got, r.kind)
	}
	e.insights.ran = nil
	if !slices.Equal(got, kinds) {
		e.t.Fatalf("ran %v, want %v", got, kinds)
	}
}

// One query runs at a time across all projects, and three times as long as it took passes
// before the next, in the next pass too. A pass starts none after two minutes, and the next
// one goes on with the project after the last.
func TestPassSpreadsItsQueriesOut(t *testing.T) {
	e := newEnv(t)
	e.insights.cores = 16
	var projects []string
	for range 2 {
		id, _ := e.warmBoard("first", "second", "third")
		projects = append(projects, id)
	}
	slices.Sort(projects)

	e.pass()
	if n := len(e.insights.ran); n != 4 {
		t.Errorf("the first pass ran %d queries, want the 4 that start within two minutes", n)
	}
	e.pass() // at once, before the last query's rest is over
	wantAt := []time.Duration{0, 40, 80, 120, 160, 200}
	if len(e.insights.ran) != len(wantAt) {
		t.Fatalf("ran %v, want %d queries", e.insights.ran, len(wantAt))
	}
	for i, r := range e.insights.ran {
		if want := (ran{kind: []string{"first", "second", "third"}[i/2], at: wantAt[i] * time.Second, threads: 4}); r != want {
			t.Errorf("query %d = %+v, want %+v", i, r, want)
		}
	}
	e.insights.ran = nil
	e.pass() // all recent now
	e.wantRan()
}

func TestAPassOnASmallServerUsesOneCore(t *testing.T) {
	e := newEnv(t)
	e.insights.cores = 2
	e.warmBoard("only")
	e.pass()
	if got := e.insights.ran[0].threads; got != 1 {
		t.Errorf("ran on %d threads, want 1", got)
	}
}

// A long rest is left to the next pass rather than slept through with the lock held.
func TestAPassDoesNotWaitForARestThatOutlastsIt(t *testing.T) {
	e := newEnv(t)
	projectID, _ := e.warmBoard("only")
	e.must(e.store.Rest(t.Context(), projectID, start.Add(startFor+time.Second)))
	e.pass()
	e.wantRan()
	if !e.at.Equal(start) {
		t.Errorf("the pass slept %s", e.at.Sub(start))
	}
	e.at = start.Add(5 * time.Minute)
	e.pass()
	e.wantRan("only")
}

func TestWhatAPassSkips(t *testing.T) {
	e := newEnv(t)
	_, questions := e.warmBoard("busy", "refreshed", "other")
	e.insights.outcomes = map[string]coreinsights.Outcome{"busy": coreinsights.OutcomeBusy}
	// While the pass waits for its turn, a viewer refreshes a tile.
	e.svc.sleep = func(ctx context.Context, d time.Duration) error {
		e.must(e.answer(questions[1], e.at))
		return e.sleep(ctx, d)
	}
	e.pass()
	e.wantRan("other")
}

// A question that fails, or takes over two minutes, waits for its project's next day. The
// others go on.
func TestAQueryThatFailsIsLeftToViewersForTheDay(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("broken", "slow", "fine")
	e.insights.outcomes = map[string]coreinsights.Outcome{"broken": coreinsights.OutcomeFailed, "slow": coreinsights.OutcomeCutOff}
	e.pass()
	e.wantRan("broken", "slow", "fine")

	e.at = time.Date(2026, 12, 17, 4, 59, 0, 0, time.UTC) // a minute to midnight in New York
	e.pass()
	e.wantRan()

	e.at = e.at.Add(2 * time.Minute)
	e.insights.outcomes = nil
	e.pass()
	e.insights.ran = e.insights.ran[:2] // the other one can be due too, if its own time is at once
	e.wantRan("broken", "slow")
}

// A question whose answer an erasure kept from being stored is still due in the next pass.
func TestAnAnswerThatWasNotStored(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("only")
	e.insights.outcomes = map[string]coreinsights.Outcome{"only": coreinsights.OutcomeErased}
	e.pass()
	e.wantRan("only")
	e.insights.outcomes = nil
	e.pass()
	e.wantRan("only")
}

func TestAPassFailsWhenEveryQueryDoes(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("broken", "broken-too")
	e.insights.outcomes = map[string]coreinsights.Outcome{"broken": coreinsights.OutcomeFailed, "broken-too": coreinsights.OutcomeFailed}
	if err := e.svc.Pass(t.Context()); err == nil {
		t.Error("Pass = nil, want an error")
	}
	// Three times its 10 s would be less than the least rest after a failed query.
	if rest := e.insights.ran[1].at - took; rest != failRest {
		t.Errorf("rested %s after a failed query, want %s", rest, failRest)
	}
	e.wantRan("broken", "broken-too")
}

// ClickHouse going away fails the pass, and no question is blamed for it.
func TestAPassFailsWhenClickHouseGoesAway(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("first", "second")
	down := errors.New("connection refused")
	e.insights.during = func() { e.insights.down = down }
	if err := e.svc.Pass(t.Context()); !errors.Is(err, down) {
		t.Errorf("Pass = %v, want %v", err, down)
	}
	e.wantRan("first")

	e.insights.during, e.insights.down = nil, nil
	e.pass()
	e.wantRan("first", "second")
}

// A pass that is stopped leaves its rest to the next one, and blames no question.
func TestAStoppedPass(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("only")
	ctx, cancel := context.WithCancel(t.Context())
	e.insights.during = cancel
	if err := e.svc.Pass(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Pass = %v, want %v", err, context.Canceled)
	}
	e.insights.during = nil
	e.insights.ran = nil
	e.pass()
	if len(e.insights.ran) != 1 || e.insights.ran[0].at != 4*took {
		t.Errorf("ran %+v, want the question once its rest is over", e.insights.ran)
	}
}

// A tile that became fast, or whose answer is too big to store, is live from then on. Opened on
// a Wednesday from a timezone where it was still Tuesday, a chart by week is listed as starting a
// day earlier than the app's. On Thursday both start in the same week, and the cron's run has
// the app's name.
func TestALiveTileLeavesTheList(t *testing.T) {
	for name, outcome := range map[string]coreinsights.Outcome{"fast": coreinsights.OutcomeFast, "too big": coreinsights.OutcomeTooBig} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			projectID := e.project()
			_, specs := e.board(projectID, last30, 0, trends("only"))
			from, to := tilecache.Range{Days: 30, Shift: 1}.At(start, week, mustLoad(t, zone))
			q, _ := e.asks(projectID, specs[0], from, to, week, start)
			if app, _ := e.app(projectID, specs[0], 30, week, start); app.ID() == q.ID() {
				t.Fatalf("both are listed as %s", q.ID())
			}
			e.view(q, start)
			e.at = start.AddDate(0, 0, 1)

			e.insights.outcomes = map[string]coreinsights.Outcome{"only": outcome}
			e.pass()
			e.wantRan("only")
			if got := e.list(projectID); len(got) != 0 {
				t.Errorf("still on the list: %v", got)
			}
		})
	}
}

// A board that nobody opens is refreshed once a day for two weeks.
func TestABoardNobodyOpens(t *testing.T) {
	e := newEnv(t)
	e.warmBoard("only")
	e.pass()
	e.wantRan("only")

	days := 0
	for range 20 * 24 * 2 {
		e.at = e.at.Add(30 * time.Minute)
		e.pass()
		if n := len(e.insights.ran); n > 1 {
			t.Fatalf("a pass ran the question %d times", n)
		} else if n == 1 {
			at := e.at.In(mustLoad(t, zone))
			if at.Hour()*60+at.Minute() > 6*60+30 { // the first pass after its own time, which can be just before 6
				t.Errorf("refreshed at %s, want it in the day's first 6 hours", at)
			}
			days++
		}
		e.insights.ran = nil
	}
	if days != 14 {
		t.Errorf("refreshed on %d days, want 14", days)
	}
}

// A deleted project's board isn't run.
func TestADeletedProject(t *testing.T) {
	e := newEnv(t)
	deleted, _ := e.warmBoard("deleted")
	e.warmBoard("live")
	e.exec("update projects set deletion_time = now() where id = $1", deleted)
	e.pass()
	e.wantRan("live")
}

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(fmt.Errorf("load %s: %w", name, err))
	}
	return loc
}
