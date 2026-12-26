package ideas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/core/insights"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// createIn is create in any project.
func (s *store) createIn(t *testing.T, project string, event *commonv1.EventFilter, outcome *ideasv1.Outcome) *ideasv1.Idea {
	t.Helper()
	idea, err := s.Create(t.Context(), project, s.person, event, outcome)
	if err != nil {
		t.Fatal(err)
	}
	return idea
}

// testedAt is when an idea was tested, also a deleted one. It is zero when it never was.
func (s *store) testedAt(t *testing.T, idea *ideasv1.Idea) time.Time {
	t.Helper()
	var at *time.Time
	if err := s.pg.QueryRow(t.Context(), "select test_time from ideas where id = $1", idea.GetId()).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at == nil {
		return time.Time{}
	}
	return at.UTC()
}

// logged collects what the test logs.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &logs
}

// pass is Pass, without whether the job works.
func (l *lab) pass(ctx context.Context, now time.Time) error {
	_, err := l.Pass(ctx, now)
	return err
}

func (s *store) setTested(t *testing.T, at time.Time, ideas ...*ideasv1.Idea) {
	t.Helper()
	for _, idea := range ideas {
		s.exec(t, "update ideas set test = '{}', test_time = $2 where id = $1", idea.GetId(), at)
	}
}

func TestPass(t *testing.T) {
	l := newLab(t, visitors("v", 240, at(205, 2, 0))...) // enough for an answer from 90 days
	insert(t, l.ch, l.other, visitors("w", 240, at(205, 2, 0)))
	signup, purchase := reaches(does("signup")), reaches(does("purchase"))
	last := l.createIn(t, l.project, does("invite_sent"), comesBack())
	longAgo := l.createIn(t, l.other, does("invite_sent"), signup)
	never := l.createIn(t, l.project, does("invite_sent"), signup)
	withIt := l.createIn(t, l.project, does("search"), signup)
	today := l.createIn(t, l.project, does("search"), purchase)
	l.setTested(t, at(289, 3, 30), last, withIt)
	l.setTested(t, at(280, 3, 30), longAgo)
	l.setTested(t, at(290, 0, 0), today)

	deleted := l.createIn(t, l.project, does("tour_taken"), purchase)
	l.delete(t, deleted)
	gone := xid.New().String()
	l.exec(t, "insert into projects (id, org_id, display_name) select $1, org_id, 'gone' from projects where id = $2", gone, l.project)
	inGone := l.createIn(t, gone, does("invite_sent"), signup)
	l.exec(t, "update projects set deletion_time = now() where id = $1", gone)
	newer := l.createIn(t, l.other, does("search"), purchase)
	l.exec(t, `update ideas set outcome = '{"addedLater": {}}' where id = $1`, newer.GetId())

	if err := l.pass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		idea *ideasv1.Idea
		want time.Time
	}{
		"tested last night": {last, lastNight}, "tested long ago": {longAgo, lastNight}, "never tested": {never, lastNight},
		"with one that never was": {withIt, lastNight}, "tested since midnight": {today, at(290, 0, 0)},
		"deleted": {deleted, time.Time{}}, "of a deleted project": {inGone, time.Time{}}, "of a newer version": {newer, time.Time{}},
	} {
		if got := l.testedAt(t, c.idea); !got.Equal(c.want) {
			t.Errorf("the idea %s: tested at %v, want %v", name, got, c.want)
		}
	}
	signsUp := []string{"ideas count", "ideas arrivals"} // once for both ideas of the project
	want := slices.Concat(signsUp, signsUp, []string{"ideas first visitors", "ideas count", "ideas cookieless count", "ideas arrivals"})
	whose := []string{l.project, l.project, l.other, l.other, l.project, l.project, l.project, l.project}
	if !slices.Equal(l.asked, want) || !slices.Equal(l.about, whose) {
		t.Errorf("the queries were %q about %q, want %q about %q", l.asked, l.about, want, whose)
	}

	l.asked = nil
	if err := l.pass(t.Context(), lastNight.Add(time.Hour)); err != nil || len(l.asked) != 0 {
		t.Errorf("a second pass = %v after %q, want nothing to do", err, l.asked)
	}
}

// The job runs every hour, and a project's ideas have their turn in the first run after its own midnight.
func TestPassTestsEachProjectOnceADay(t *testing.T) {
	l := newLab(t)
	names := map[string]string{}
	for name, zone := range map[string]string{"India": "Asia/Kolkata", "California": "America/Los_Angeles", "no zone": ""} {
		id := xid.New().String()
		names[id] = name
		l.exec(t, `insert into projects (id, org_id, display_name, reporting_timezone)
			select $1, org_id, $3, $4 from projects where id = $2`, id, l.project, name, zone)
		l.createIn(t, id, does("invite_sent"), reaches(does("signup")))
	}
	got := map[string][]string{}
	for hour := range 48 {
		now := at(290, hour, 40)
		for _, project := range l.turns(t, now) {
			got[names[project]] = append(got[names[project]], now.Format("2 15:04"))
		}
	}
	want := map[string][]string{ // the first run ever tests them all
		"India": {"15 00:40", "15 18:40", "16 18:40"}, "California": {"15 00:40", "15 08:40", "16 08:40"}, "no zone": {"15 00:40", "16 00:40"},
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("their turns were %q, want %q", got, want)
	}
}

// manyIdeas is a lab with an idea more than one query holds, all about one outcome. The last one is the newest.
func manyIdeas(t *testing.T) (l *lab, ideas []*ideasv1.Idea) {
	t.Helper()
	l = newLab(t, visitors("v", 100, at(250, 2, 0))...)
	for i := range 21 {
		ideas = append(ideas, l.create(t, does(fmt.Sprint("step_", i)), reaches(does("signup"))))
	}
	return l, ideas
}

func TestPassSplitsManyIdeas(t *testing.T) {
	l, _ := manyIdeas(t)
	if err := l.pass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	saved, err := l.List(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(saved, func(idea *ideasv1.Idea) bool { return !idea.HasTest() }); i >= 0 {
		t.Errorf("%v has no test", saved[i])
	}
	// Nobody did any of that, so they get a year too.
	if two := []string{"ideas count", "ideas arrivals", "ideas count", "ideas arrivals"}; !slices.Equal(l.asked, slices.Concat(two, two)) {
		t.Errorf("the queries were %q, want %q twice", l.asked, two)
	}
}

// One idea can bring down every pass that reads it. Those of the same outcome that aren't read with it still get a test.
func TestPassMarksOnlyWhatItReadsNext(t *testing.T) {
	l, ideas := manyIdeas(t)
	pass := func(now time.Time) {
		t.Helper()
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		l.before = func() error {
			if slices.Contains(l.args, any("step_0")) {
				stop()
			}
			return ctx.Err()
		}
		if err := l.pass(ctx, now); !errors.Is(err, context.Canceled) {
			t.Fatalf("a pass that was stopped = %v, want why", err)
		}
	}
	pass(lastNight)
	pass(lastNight.Add(day))
	if got, want := l.testedAt(t, ideas[20]), lastNight.Add(day); !got.Equal(want) {
		t.Errorf("the idea that had no turn the first night was tested at %v, want %v", got, want)
	}
}

func TestPassWhenReadsFail(t *testing.T) {
	l, fails, works := twoIdeas(t)
	l.before = func() error {
		if l.about[len(l.about)-1] == l.project {
			return errors.New("refused")
		}
		return nil
	}
	if err := l.pass(t.Context(), lastNight); err != nil {
		t.Errorf("a pass with one failure = %v, want nil", err)
	}
	if got := l.testedAt(t, fails); !got.IsZero() {
		t.Errorf("the idea that couldn't be tested was, at %v", got)
	}
	if got := l.testedAt(t, works); !got.Equal(lastNight) {
		t.Errorf("the other project's idea was tested at %v, want %v", got, lastNight)
	}
	l.setTested(t, lastNight.Add(day), works)
	if err := l.pass(t.Context(), lastNight.Add(day)); err == nil {
		t.Error("a pass that tested nothing = nil, want an error")
	}
	// Deleted while it is tested, an idea is no failure.
	l.setTested(t, lastNight.Add(2*day), works)
	l.before = func() error { l.before = nil; return l.Delete(t.Context(), l.project, fails.GetId()) }
	if err := l.pass(t.Context(), lastNight.Add(2*day)); err != nil {
		t.Errorf("a pass whose only idea was deleted meanwhile = %v, want nil", err)
	}
}

// Nobody can do anything at night about a project that is too big for a query, so that is no failure. It doesn't show that the
// job works either, since a slow ClickHouse makes every project look too big.
func TestPassSaysWhetherTheJobWorks(t *testing.T) {
	logs := logged(t)
	l, _, _ := twoIdeas(t)
	var answers [2]error
	l.before = func() error {
		if l.about[len(l.about)-1] == l.project {
			return answers[0]
		}
		return answers[1]
	}
	limit := func(reason commonerrorsv1.ErrorReason) error {
		return &insights.LimitError{Reason: reason, Message: "at a limit"}
	}
	tooSlow, tooMuch := limit(commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW), limit(commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY)
	noAnswer, refused := limit(commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME), errors.New("refused")
	for night, c := range []struct {
		name    string
		answers [2]error
		works   bool
		fails   bool
		says    string
	}{
		{"both are tested", [2]error{}, true, false, "tested=2 failed=0 left=0"},
		{"one is tested", [2]error{refused, nil}, true, false, "tested=1 failed=1 left=0"},
		{"both hit a limit", [2]error{tooSlow, tooMuch}, false, false, "tested=0 failed=2 left=0"},
		{"one hits a limit, and one fails", [2]error{tooSlow, refused}, false, true, "tested=0 failed=2 left=0"},
		{"ClickHouse doesn't answer", [2]error{noAnswer, noAnswer}, false, true, "tested=0 failed=2 left=0"},
	} {
		answers = c.answers
		logs.Reset()
		if works, err := l.Pass(t.Context(), lastNight.Add(time.Duration(night)*day)); works != c.works || (err != nil) != c.fails {
			t.Errorf("%s: Pass = %t, %v, want %t, and an error = %t", c.name, works, err, c.works, c.fails)
		}
		if !strings.Contains(logs.String(), c.says) {
			t.Errorf("%s: the pass says %q, want %s", c.name, logs, c.says)
		}
	}
}

// By the time of their turn, all the ideas that a pass listed can be deleted or taken by another one. It has tested nothing
// then, so it doesn't say that the job works.
func TestPassThatTestsNothingItListed(t *testing.T) {
	l, deleted, taken := twoIdeas(t)
	l.before = func() error {
		l.before = nil
		l.exec(t, "update ideas set attempt_time = $2 where id = $1", taken.GetId(), lastNight.Add(-time.Minute)) // by another pass
		return l.Delete(t.Context(), l.project, deleted.GetId())
	}
	if works, err := l.Pass(t.Context(), lastNight); err != nil || works || !slices.Equal(slices.Compact(l.about), []string{l.project}) {
		t.Errorf("Pass = %t, %v after queries about %q, want false, and no error", works, err, l.about)
	}
}

// Without that, it would fail every hour. The runs in between have nothing to do, so they log no failure, and they don't say
// that the job works.
func TestPassTriesInVainOnceADay(t *testing.T) {
	logs := logged(t)
	for name, breaks := range map[string]func(l *lab, idea *ideasv1.Idea){
		"it can't be tested": func(l *lab, _ *ideasv1.Idea) { l.before = func() error { return errors.New("refused") } },
		"it can't be read": func(l *lab, idea *ideasv1.Idea) {
			l.exec(t, "update ideas set event = '[]' where id = $1", idea.GetId())
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			breaks(l, l.create(t, does("invite_sent"), reaches(does("signup"))))
			for _, c := range []struct {
				at    time.Time
				fails bool
			}{{lastNight, true}, {lastNight.Add(time.Hour), false}, {lastNight.Add(day), true}} {
				logs.Reset()
				if works, err := l.Pass(t.Context(), c.at); works || (err != nil) != c.fails {
					t.Errorf("at %v, Pass = %t, %v, want false, and an error = %t", c.at, works, err, c.fails)
				}
				if strings.Contains(logs.String(), "ideas failed") != c.fails {
					t.Errorf("at %v, the pass says %q, want a failure in it = %t", c.at, logs, c.fails)
				}
			}
		})
	}
}

// An idea that can't be read is one that couldn't be tested. One about an outcome that only a newer version knows is not, and
// neither is one of a deleted project.
func TestPassWithUnreadableIdeas(t *testing.T) {
	logs := logged(t)
	l := newLab(t, visitors("v", 100, at(250, 2, 0))...)
	newer := l.create(t, does("search"), reaches(does("purchase")))
	l.exec(t, `update ideas set outcome = '{"addedLater": {}}' where id = $1`, newer.GetId())
	garbled := func(project string) {
		idea := l.createIn(t, project, does("tour_taken"), reaches(does("signup")))
		l.exec(t, "update ideas set event = '[]' where id = $1", idea.GetId())
	}
	garbled(l.other)
	l.exec(t, "update projects set deletion_time = now() where id = $1", l.other)
	if works, err := l.Pass(t.Context(), lastNight); err != nil || !works {
		t.Errorf("a pass with only an idea of a newer version and one of a deleted project = %t, %v, want that it works", works, err)
	}
	garbled(l.project)
	logs.Reset()
	if err := l.pass(t.Context(), lastNight); err == nil || strings.Count(logs.String(), "ideas failed") != 2 {
		t.Errorf("a pass with only an idea that can't be read = %v and says %q, want an error, once why and once that none could be tested", err, logs)
	}
	l.create(t, does("invite_sent"), reaches(does("signup")))
	logs.Reset()
	if err := l.pass(t.Context(), lastNight.Add(day)); err != nil || !strings.Contains(logs.String(), "tested=1 failed=1 left=0") {
		t.Errorf("a pass that could test another = %v and says %q, want tested=1 failed=1 left=0", err, logs)
	}
}

// An idea that can't be read has its turn in the same order as the others, or a few of them would come before everybody else's.
func TestPassKeepsUnreadableIdeasInOrder(t *testing.T) {
	l := newLab(t)
	idea := func(name string, tested, tried *time.Time, garbled bool) string {
		idea := l.create(t, does("invite_sent"), reaches(does(name))) // about an outcome of its own, so that it is read alone
		l.exec(t, `update ideas set test = case when $2::timestamptz is not null then '{}'::jsonb end, test_time = $2, attempt_time = $3,
			event = case when $4 then '[]' else event end where id = $1`, idea.GetId(), tested, tried, garbled)
		return idea.GetId()
	}
	dayBefore, twoBefore := lastNight.Add(-day), lastNight.Add(-2*day)
	want := []string{
		idea("never tested", nil, nil, false), idea("never tested, unreadable", nil, nil, true), idea("tested", &dayBefore, nil, false),
		idea("untried for longest, unreadable", nil, &twoBefore, true), idea("tried in vain", nil, &dayBefore, false),
		idea("tried in vain, unreadable", nil, &dayBefore, true),
	}
	due, _, err := l.due(t.Context(), lastNight)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, batch := range due {
		for _, trial := range batch.trials {
			got = append(got, trial.GetId())
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("their turns come in the order %q, want %q", got, want)
	}
}

// twoIdeas is a lab with an idea in each of two projects. That of l.project is the older one, so it comes first.
func twoIdeas(t *testing.T) (l *lab, first, second *ideasv1.Idea) {
	t.Helper()
	l = newLab(t, visitors("v", 100, at(250, 2, 0))...)
	insert(t, l.ch, l.other, visitors("w", 100, at(250, 2, 0)))
	signup := reaches(does("signup"))
	return l, l.createIn(t, l.project, does("invite_sent"), signup), l.createIn(t, l.other, does("invite_sent"), signup)
}

// turns runs a pass and returns the projects whose ideas had their turn, in that order.
func (l *lab) turns(t *testing.T, now time.Time) []string {
	t.Helper()
	l.about = nil
	if err := l.pass(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	return slices.Compact(l.about)
}

// failFirst runs a pass in which the first of two ideas can't be tested. With stop, that ends it before the other's turn.
func (l *lab) failFirst(t *testing.T, stop bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l.before = func() error {
		switch {
		case l.about[len(l.about)-1] != l.project:
			return nil
		case stop:
			cancel()
			return ctx.Err()
		}
		return &insights.LimitError{Message: "too slow"}
	}
	if err := l.pass(ctx, lastNight); (err != nil) != stop {
		t.Fatalf("the first night = %v, want an error = %t", err, stop)
	}
	l.before = nil
}

// What can't be tested comes last the next night, or a few such ideas could take everybody's time every night.
func TestPassTriesWhatFailedLast(t *testing.T) {
	for name, stop := range map[string]bool{"when its test failed": false, "when its test ended the pass": true} {
		t.Run(name, func(t *testing.T) {
			l, _, _ := twoIdeas(t)
			l.failFirst(t, stop)
			if got, want := l.turns(t, lastNight.Add(day)), []string{l.other, l.project}; !slices.Equal(got, want) {
				t.Errorf("the next night the turns were %q, want %q", got, want)
			}
			// It has been tested by then, so it is like any other again.
			if got, want := l.turns(t, lastNight.Add(2*day)), []string{l.project, l.other}; !slices.Equal(got, want) {
				t.Errorf("the night after the turns were %q, want %q", got, want)
			}
		})
	}
}

// A test that somebody asked for says as well that it can be tested.
func TestPassAfterSomebodyTestedWhatFailed(t *testing.T) {
	l, first, second := twoIdeas(t)
	l.failFirst(t, false)
	if _, err := l.Test(t.Context(), l.project, "", first.GetId(), lastNight.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Test(t.Context(), l.other, "", second.GetId(), lastNight.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, want := l.turns(t, lastNight.Add(day)), []string{l.project, l.other}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
}

// Ideas about one outcome are tested together, but not one that failed with one that didn't, or either would lose its turn.
func TestPassKeepsWhatFailedApart(t *testing.T) {
	l, _, _ := twoIdeas(t)
	l.failFirst(t, false)
	l.create(t, does("search"), reaches(does("signup")))
	if got, want := l.turns(t, lastNight.Add(day)), []string{l.project, l.other, l.project}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
}

// Those that fail take turns too, or one that brings the pass down would do so every night before the others have theirs.
func TestPassTriesTheLongestUntriedFirst(t *testing.T) {
	l, first, second := twoIdeas(t)
	l.exec(t, "update ideas set attempt_time = $2 where id = $1", first.GetId(), at(289, 3, 30))
	l.exec(t, "update ideas set attempt_time = $2 where id = $1", second.GetId(), at(288, 3, 30))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	l.before = func() error { stop(); return ctx.Err() }
	if err := l.pass(ctx, lastNight); !errors.Is(err, context.Canceled) || !slices.Equal(l.about, []string{l.other}) {
		t.Fatalf("a pass that was stopped = %v after queries about %q, want why after one about %q", err, l.about, l.other)
	}
	l.before = nil
	if got, want := l.turns(t, lastNight.Add(day)), []string{l.project, l.other}; !slices.Equal(got, want) {
		t.Errorf("the next night the turns were %q, want %q", got, want)
	}
}

// An idea that changed since the pass listed it isn't read. It wasn't tried in vain, so it isn't last the next night.
func TestPassWhenAnIdeaChangesBeforeItsTurn(t *testing.T) {
	for name, c := range map[string]struct {
		meanwhile, byDay func(ctx context.Context, l *lab, idea *ideasv1.Idea) error
	}{
		"somebody tests it": {
			meanwhile: func(ctx context.Context, l *lab, idea *ideasv1.Idea) error { // asked for just before the pass began
				_, err := NewService(l.pg, l.real, l.goals).Test(ctx, l.other, "", idea.GetId(), lastNight.Add(-time.Minute))
				return err
			},
			byDay: func(context.Context, *lab, *ideasv1.Idea) error { return nil },
		},
		"somebody deletes it, and writes it again": {
			meanwhile: func(ctx context.Context, l *lab, idea *ideasv1.Idea) error {
				return l.Delete(ctx, l.other, idea.GetId())
			},
			byDay: func(ctx context.Context, l *lab, idea *ideasv1.Idea) error {
				_, err := l.Create(ctx, l.other, l.person, idea.GetEvent(), idea.GetOutcome())
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, _, second := twoIdeas(t)
			l.before = func() error { l.before = nil; return c.meanwhile(t.Context(), l, second) }
			if got, want := l.turns(t, lastNight), []string{l.project}; !slices.Equal(got, want) {
				t.Errorf("the turns were %q, want %q", got, want)
			}
			if err := c.byDay(t.Context(), l, second); err != nil {
				t.Fatal(err)
			}
			if got, want := l.turns(t, lastNight.Add(day)), []string{l.other, l.project}; !slices.Equal(got, want) {
				t.Errorf("the next night the turns were %q, want %q", got, want)
			}
		})
	}
}

// The pass lists the ideas once, which can be most of an hour before their turn.
func TestPassWhenAProjectIsDeletedBeforeItsTurn(t *testing.T) {
	logs := logged(t)
	l, _, _ := twoIdeas(t)
	l.before = func() error {
		l.before = nil
		l.exec(t, "update projects set deletion_time = now() where id = $1", l.other)
		return nil
	}
	if got, want := l.turns(t, lastNight), []string{l.project}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
	if want := "tested=1 failed=0 left=0"; !strings.Contains(logs.String(), want) {
		t.Errorf("the pass says %q, want %s", logs, want)
	}
}

// Somebody can change a project's time zone after the pass has listed its ideas. They have their turn in the next pass then.
// Tested up to the old midnight, they would count as tested that day, and whoever came until the new one would have to wait.
func TestPassWhenATimeZoneChangesBeforeItsTurn(t *testing.T) {
	l, _, second := twoIdeas(t)
	l.before = func() error {
		l.before = nil
		l.exec(t, "update projects set reporting_timezone = 'America/Sao_Paulo' where id = $1", l.other) // midnight is at 3:00 UTC
		return nil
	}
	if got, want := l.turns(t, lastNight), []string{l.project}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
	if got, want := l.turns(t, lastNight.Add(time.Hour)), []string{l.other}; !slices.Equal(got, want) {
		t.Errorf("an hour later the turns were %q, want %q", got, want)
	}
	if got, want := l.testedAt(t, second), lastNight.Add(time.Hour); !got.Equal(want) {
		t.Errorf("the idea was tested at %v, want %v", got, want)
	}
}

// A pass that lost its lock can go on beside a later one. What that one has tried isn't tried again on the same day, and it is
// the last the next night.
func TestPassLeavesWhatAnotherTried(t *testing.T) {
	for name, began := range map[string]time.Time{"an earlier one": lastNight.Add(-time.Hour), "a later one": lastNight.Add(time.Hour)} {
		t.Run(name, func(t *testing.T) {
			l, _, second := twoIdeas(t)
			l.before = func() error {
				l.before = nil
				l.exec(t, "update ideas set attempt_time = $2 where id = $1", second.GetId(), began)
				return nil
			}
			if got, want := l.turns(t, lastNight), []string{l.project}; !slices.Equal(got, want) {
				t.Errorf("the turns were %q, want %q", got, want)
			}
			if got, want := l.turns(t, lastNight.Add(day)), []string{l.project, l.other}; !slices.Equal(got, want) {
				t.Errorf("the next night the turns were %q, want %q", got, want)
			}
		})
	}
}

// The mark is written before the test. Where that fails, these ideas couldn't be tested, and the others still can.
func TestPassWhenItCannotMark(t *testing.T) {
	logs := logged(t)
	l, first, second := twoIdeas(t)
	l.exec(t, "create function refuse() returns trigger language plpgsql as 'begin raise exception ''refused''; end'")
	l.exec(t, fmt.Sprintf(`create trigger refuse before update of attempt_time on ideas for each row
		when (new.project_id = '%s' and new.attempt_time is not null) execute function refuse()`, l.project))
	if got, want := l.turns(t, lastNight), []string{l.other}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
	if first, second := l.testedAt(t, first), l.testedAt(t, second); !first.IsZero() || !second.Equal(lastNight) {
		t.Errorf("the ideas were tested at %v and %v, want never and %v", first, second, lastNight)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 || !strings.Contains(logs.String(), "tested=1 failed=1 left=0") {
		t.Errorf("the pass logs %d errors and says %q, want one, and tested=1 failed=1 left=0", n, logs)
	}
}

// Somebody can test an idea once the job has begun. Their test is newer and stays, and the job is done with that idea.
func TestPassWhenSomebodyTestsMeanwhile(t *testing.T) {
	logs := logged(t)
	l := newLab(t, visitors("v", 30, at(205, 2, 0))...)
	idea, theirs := l.create(t, does("invite_sent"), comesBack()), lastNight.Add(time.Minute)
	other := NewService(l.pg, l.real, l.goals)
	l.before = func() error {
		l.before = nil
		_, err := other.Test(t.Context(), l.project, "", idea.GetId(), theirs)
		return err
	}
	if err := l.pass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	if got := l.testedAt(t, idea); !got.Equal(theirs) {
		t.Errorf("the idea was tested at %v, want theirs of %v to stay", got, theirs)
	}
	if want := "tested=1 failed=0 left=0"; !strings.Contains(logs.String(), want) {
		t.Errorf("the pass says %q, want %s", logs, want)
	}
	l.asked = nil
	if err := l.pass(t.Context(), lastNight.Add(time.Hour)); err != nil || len(l.asked) != 0 {
		t.Errorf("another pass that night = %v after %q, want nothing to do", err, l.asked)
	}
}

// A pass that was stopped says so on its span, and only once.
func TestPassRecordsThatItWasStopped(t *testing.T) {
	for name, answer := range map[string]error{
		"while a query runs":         nil, // so the real one meets the stop
		"after one that hit a limit": &insights.LimitError{Message: "too slow"},
	} {
		t.Run(name, func(t *testing.T) {
			l, _, _ := twoIdeas(t)
			spans := tracetest.NewSpanRecorder()
			ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("").Start(t.Context(), "pass")
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			l.before = func() error { stop(); return answer }
			if err := l.pass(ctx, lastNight); !errors.Is(err, context.Canceled) {
				t.Errorf("a pass that was stopped = %v, want why", err)
			}
			span.End()
			if events := spans.Ended()[0].Events(); len(events) != 1 {
				t.Errorf("its span has %d errors, want that it was stopped: %v", len(events), events)
			}
		})
	}
}

func TestPassInTime(t *testing.T) {
	l := newLab(t, visitors("v", 100, at(250, 2, 0))...)
	idea := l.create(t, does("invite_sent"), reaches(does("signup")))
	short, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	if works, err := l.Pass(short, lastNight); err != nil || works || len(l.asked) != 0 {
		t.Errorf("a pass with 9 minutes left = %t, %v after %q, want it to start nothing, and not to say that the job works", works, err, l.asked)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	l.before = func() error { stop(); return ctx.Err() }
	if err := l.pass(ctx, lastNight); !errors.Is(err, context.Canceled) {
		t.Errorf("a pass that was stopped = %v, want why", err)
	}
	l.before = nil
	long, cancel := context.WithTimeout(t.Context(), 11*time.Minute)
	defer cancel()
	if err := l.pass(long, lastNight.Add(day)); err != nil || !l.testedAt(t, idea).Equal(lastNight.Add(day)) {
		t.Errorf("a pass with 11 minutes left = %v, want it to test the idea", err)
	}
	if works, err := l.Pass(short, lastNight.Add(day)); err != nil || !works {
		t.Errorf("a pass with 9 minutes left and nothing left to do = %t, %v, want that the job works", works, err)
	}
}
