package ideas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/insights"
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
	garbled := l.createIn(t, l.other, does("tour_taken"), purchase)
	l.exec(t, "update ideas set event = '[]' where id = $1", garbled.GetId())

	if err := l.Pass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		idea *ideasv1.Idea
		want time.Time
	}{
		"tested last night": {last, lastNight}, "tested long ago": {longAgo, lastNight}, "never tested": {never, lastNight},
		"with one that never was": {withIt, lastNight}, "tested since midnight": {today, at(290, 0, 0)},
		"deleted": {deleted, time.Time{}}, "of a deleted project": {inGone, time.Time{}}, "of a newer version": {newer, time.Time{}},
		"that can't be read": {garbled, time.Time{}},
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
	if err := l.Pass(t.Context(), lastNight.Add(time.Hour)); err != nil || len(l.asked) != 0 {
		t.Errorf("a second pass = %v after %q, want nothing to do", err, l.asked)
	}
}

// One query holds 20 ideas.
func TestPassSplitsManyIdeas(t *testing.T) {
	l := newLab(t, visitors("v", 100, at(250, 2, 0))...)
	for i := range 21 {
		l.create(t, does(fmt.Sprint("step_", i)), reaches(does("signup")))
	}
	if err := l.Pass(t.Context(), lastNight); err != nil {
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

func TestPassWhenReadsFail(t *testing.T) {
	l := newLab(t, visitors("v", 100, at(250, 2, 0))...)
	insert(t, l.ch, l.other, visitors("w", 100, at(250, 2, 0)))
	signup := reaches(does("signup"))
	fails, works := l.createIn(t, l.project, does("invite_sent"), signup), l.createIn(t, l.other, does("invite_sent"), signup)
	slow := &insights.LimitError{Message: "too slow"}
	l.before = func() error {
		if l.about[len(l.about)-1] == l.project {
			return slow
		}
		return nil
	}
	if err := l.Pass(t.Context(), lastNight); err != nil {
		t.Errorf("a pass with one failure = %v, want nil", err)
	}
	if got := l.testedAt(t, fails); !got.IsZero() {
		t.Errorf("the idea that couldn't be tested was, at %v", got)
	}
	if got := l.testedAt(t, works); !got.Equal(lastNight) {
		t.Errorf("the other project's idea was tested at %v, want %v", got, lastNight)
	}
	if err := l.Pass(t.Context(), lastNight); err == nil {
		t.Error("a pass that tested nothing = nil, want an error")
	}
	// Deleted while it is tested, an idea is no failure.
	l.before = func() error { l.before = nil; return l.Delete(t.Context(), l.project, fails.GetId()) }
	if err := l.Pass(t.Context(), lastNight); err != nil {
		t.Errorf("a pass whose only idea was deleted meanwhile = %v, want nil", err)
	}
}

// Somebody can test an idea once the job has begun. Their test is newer and stays, and the job is done with that idea.
func TestPassWhenSomebodyTestsMeanwhile(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	l := newLab(t, visitors("v", 30, at(205, 2, 0))...)
	idea, theirs := l.create(t, does("invite_sent"), comesBack()), lastNight.Add(time.Minute)
	other := NewService(l.pg, l.real, l.goals)
	l.before = func() error {
		l.before = nil
		_, err := other.Test(t.Context(), l.project, idea.GetId(), theirs)
		return err
	}
	if err := l.Pass(t.Context(), lastNight); err != nil {
		t.Fatal(err)
	}
	if got := l.testedAt(t, idea); !got.Equal(theirs) {
		t.Errorf("the idea was tested at %v, want theirs of %v to stay", got, theirs)
	}
	if want := "tested=1 failed=0 left=0"; !strings.Contains(logs.String(), want) {
		t.Errorf("the pass says %q, want %s", logs.String(), want)
	}
	l.asked = nil
	if err := l.Pass(t.Context(), lastNight.Add(time.Hour)); err != nil || len(l.asked) != 0 {
		t.Errorf("another pass that night = %v after %q, want nothing to do", err, l.asked)
	}
}

func TestPassInTime(t *testing.T) {
	l := newLab(t, visitors("v", 100, at(250, 2, 0))...)
	idea := l.create(t, does("invite_sent"), reaches(does("signup")))
	short, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	if err := l.Pass(short, lastNight); err != nil || len(l.asked) != 0 {
		t.Errorf("a pass with 9 minutes left = %v after %q, want it to start nothing", err, l.asked)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	l.before = func() error { stop(); return ctx.Err() }
	if err := l.Pass(ctx, lastNight); !errors.Is(err, context.Canceled) {
		t.Errorf("a pass that was stopped = %v, want why", err)
	}
	l.before = nil
	long, cancel := context.WithTimeout(t.Context(), 11*time.Minute)
	defer cancel()
	if err := l.Pass(long, lastNight); err != nil || !l.testedAt(t, idea).Equal(lastNight) {
		t.Errorf("a pass with 11 minutes left = %v, want it to test the idea", err)
	}
}
