package demo

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/testing/protocmp"

	seed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/core/notes"
	"github.com/pug-sh/pug/internal/core/projects"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// smallShop is a demo of a tenth of the usual size, in a test's databases.
type smallShop struct {
	ch     *chdb.Conn
	pg     *pgxpool.Pool
	now    time.Time
	start  time.Time // of the history, in the month that now is in
	months int       // what the next build asks for

	story *seed.Stream // the script's, played by checkEvents alone
	ids   []string     // of the events that it has played so far
}

func newSmallShop(t *testing.T, now time.Time) *smallShop {
	t.Helper()
	return &smallShop{ch: testutil.SetupClickHouse(t).Conn, pg: testutil.SetupPostgres(t).PgW, now: now, start: seed.HistoryStart(now, 0)}
}

const smallSize = 0.1

func (s *smallShop) project(t *testing.T) (dbread.Project, pgseed.Kind) {
	t.Helper()
	p, kind, err := pgseed.SeedAccount(t.Context(), s.pg, false)
	if err != nil {
		t.Fatal(err)
	}
	return p, kind
}

// build runs Build as a process of its own would. before is called ahead of each day of the history.
func (s *smallShop) build(t *testing.T, ctx context.Context, before func(*Lock)) (*Demo, error) {
	t.Helper()
	var lock *Lock
	for start := time.Now(); lock == nil; time.Sleep(20 * time.Millisecond) { // the last one's connection ends a moment after it did
		l, err := TakeLock(t.Context(), s.pg)
		if err != nil && (!errors.Is(err, ErrBusy) || time.Since(start) > 10*time.Second) {
			t.Fatal(err)
		}
		lock = l
	}
	p, kind := s.project(t)
	d, err := Build(ctx, lock, s.pg, s.ch, p, kind, BuildOptions{Months: s.months, size: smallSize, now: func() time.Time {
		before(lock)
		return s.now
	}})
	if err != nil {
		lock.Close(t.Context())
	} else {
		t.Cleanup(func() { lock.Close(context.Background()) })
	}
	return d, err
}

// newest is when the last stored event happened.
func (s *smallShop) newest(t *testing.T) time.Time {
	t.Helper()
	var at time.Time
	if err := s.ch.QueryRow(t.Context(), "SELECT max(occur_time) FROM events").Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// checkEvents compares what is stored with the script's story up to now.
func (s *smallShop) checkEvents(t *testing.T, projectID string) {
	t.Helper()
	if s.story == nil {
		script := seed.Script{ProjectID: projectID, Start: s.start, Size: smallSize}
		story, err := script.From(s.start)
		if err != nil {
			t.Fatal(err)
		}
		s.story = story
	}
	for _, e := range s.story.Until(s.now).Events {
		s.ids = append(s.ids, e.EventID)
	}
	var stored []string
	if err := s.ch.QueryRow(t.Context(), "SELECT groupArray(toString(event_id)) FROM events WHERE project_id = ?", projectID).
		Scan(&stored); err != nil {
		t.Fatal(err)
	}
	slices.Sort(s.ids)
	slices.Sort(stored)
	if !slices.Equal(s.ids, stored) {
		t.Errorf("%d events are stored, which aren't the script's %d", len(stored), len(s.ids))
	}
	// A merge can have removed a copy from the events by now. The rollup keeps it.
	var counted uint64
	if err := s.ch.QueryRow(t.Context(), `
		SELECT sum(cnt) FROM dashboard_event_rollup_daily WHERE project_id = ? AND dim_name = '$__total__'`, projectID).
		Scan(&counted); err != nil || counted != uint64(len(s.ids)) {
		t.Errorf("the rollup counts %d events (err %v), want %d", counted, err, len(s.ids))
	}
}

func (s *smallShop) notes(t *testing.T, projectID string) []*annotationsv1.Annotation {
	t.Helper()
	all, _, err := coreannotations.NewService(s.pg).List(t.Context(), projectID, s.start, s.now, 500, "")
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// ideas is how many ideas the project has.
func (s *smallShop) ideas(t *testing.T, projectID string) int {
	t.Helper()
	all, err := ideas.NewService(s.pg, nil, goals.NewService(s.pg, nil)).List(t.Context(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

// hasNote tells whether one of notes has all of parts in its text.
func hasNote(notes []*annotationsv1.Annotation, parts ...string) bool {
	return slices.ContainsFunc(notes, func(n *annotationsv1.Annotation) bool {
		return !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(n.GetText(), part) })
	})
}

// TestBuild builds the demo in three runs. The first is stopped, and the second loses its lock. What somebody removes in between stays
// removed. A fourth run goes on later.
func TestBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, s := t.Context(), newSmallShop(t, time.Date(2026, 9, 4, 9, 0, 0, 0, time.UTC))
	day := func(n int) time.Time { return s.start.AddDate(0, 0, n) }
	pastDay := func(n int) bool { return s.newest(t).After(day(n).Add(time.Hour)) }

	first, stop := context.WithCancel(ctx)
	defer stop()
	if _, err := s.build(t, first, func(*Lock) {
		if pastDay(7) {
			stop()
		}
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a build that was stopped ended with %v", err)
	}
	p, kind := s.project(t)
	if at := s.newest(t); kind != pgseed.Building || !at.Before(day(8)) || at.Before(day(8).Add(-time.Hour)) {
		t.Errorf("stopped after day 7, the demo is of kind %d with events up to %s", kind, at)
	}
	// A website sent people on day 7. Pug has looked at that day, but they have time to sign up until day 8.
	if notes := s.notes(t, p.ID); !hasNote(notes, "from reddit.com", " so far") {
		t.Errorf("no note says how the website's visitors do on their first day: %v", notes)
	}
	goalsOf := goals.NewService(s.pg, nil)
	saved, err := goalsOf.List(ctx, p.ID)
	if err != nil || len(saved) != 3 {
		t.Fatalf("the demo has %d goals (err %v), want 3", len(saved), err)
	}
	if err := goalsOf.Delete(ctx, p.ID, saved[0].ID, saved[0].Version); err != nil {
		t.Fatal(err)
	}

	s.months = 1 // too late: the history has its start
	_, err = s.build(t, ctx, func(l *Lock) {
		if pastDay(10) {
			if _, err := s.pg.Exec(ctx, "select pg_terminate_backend($1, 10000)", l.conn.PgConn().PID()); err != nil {
				t.Error(err)
			}
		}
	})
	if at := s.newest(t); err == nil || !at.Before(day(11)) {
		t.Fatalf("without its lock the build ended with %v, and events up to %s, want none after day 11", err, at)
	}
	byPug, byOwner := func(n *annotationsv1.Annotation) bool { return n.GetAuthorDisplayName() == "" }, 0
	for _, n := range s.notes(t, p.ID) {
		if byPug(n) {
			continue
		}
		byOwner++
		if err := coreannotations.NewService(s.pg).Delete(ctx, p.ID, n.GetId(), ""); err != nil {
			t.Fatal(err)
		}
	}
	if byOwner != 1 {
		t.Errorf("the owner has made %d notes, want the sale's", byOwner)
	}
	if n := s.ideas(t, p.ID); n != 0 {
		t.Errorf("a demo that isn't finished has %d ideas, which the nightly job would test on a part of its history", n)
	}

	d, err := s.build(t, ctx, func(*Lock) {})
	if err != nil {
		t.Fatal(err)
	}
	d.lock.Close(ctx)
	s.checkEvents(t, p.ID)
	p, kind = s.project(t)
	if kind != pgseed.Finished || p.DisplayName != "Pug & Pals" || !p.CreateTime.Time.Equal(s.start) {
		t.Errorf("the demo is %q of kind %d, created %s", p.DisplayName, kind, p.CreateTime.Time)
	}
	if left, err := goalsOf.List(ctx, p.ID); err != nil || !cmp.Equal(saved[1:], left, protocmp.Transform()) {
		t.Errorf("the goals are %v (err %v), want the two that were left", left, err)
	}
	if n := s.ideas(t, p.ID); n != 3 {
		t.Errorf("the demo has %d ideas, want 3", n)
	}
	written := s.notes(t, p.ID)
	if i := slices.IndexFunc(written, func(n *annotationsv1.Annotation) bool { return !byPug(n) }); i >= 0 {
		t.Errorf("a note came back: %q", written[i].GetText())
	}
	if !hasNote(written, "from reddit.com", " within a day") || !hasNote(written, "Version 3.7.0 on ") {
		t.Errorf("a note is missing on how the website's visitors did, or on the app's new version: %v", written)
	}

	// The notes job sees the demo from now on, and has nothing to add.
	if _, err := notes.NewService(s.ch, s.pg, coreannotations.NewService(s.pg), allNotes).Pass(ctx, s.now); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(written, s.notes(t, p.ID), protocmp.Transform(), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("the notes job changed the notes (-before +after):\n%s", diff)
	}

	// A finished demo keeps the name that somebody gives it. One from before there were ideas gets them.
	if _, err := s.pg.Exec(ctx, "update projects set display_name = 'Our shop' where id = $1", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "delete from ideas"); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(30 * time.Hour)
	if d, err = s.build(t, ctx, func(*Lock) {}); err != nil {
		t.Fatal(err)
	}
	if n := s.ideas(t, p.ID); n != 3 {
		t.Errorf("a demo that was finished without ideas has %d now, want 3", n)
	}
	s.checkEvents(t, p.ID)
	s.now = s.now.Add(3 * time.Hour)
	playing, stopPlaying := context.WithCancel(ctx)
	defer stopPlaying()
	played := make(chan error, 1)
	go func() { played <- d.Play(playing) }()
	for began := time.Now(); s.newest(t).Before(s.now.Add(-time.Hour)) && time.Since(began) < 30*time.Second; {
		time.Sleep(20 * time.Millisecond)
	}
	stopPlaying()
	if err := <-played; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("Play ended with %v once it was stopped", err)
	}
	if p, kind := s.project(t); kind != pgseed.Finished || p.DisplayName != "Our shop" || !p.CreateTime.Time.Equal(s.start) {
		t.Errorf("later the demo is %q of kind %d, created %s", p.DisplayName, kind, p.CreateTime.Time)
	}

	if _, err := projects.NewService(s.pg, s.pg, nil).DeleteProjectByOperator(ctx, p.ID, "test"); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(time.Hour)
	soon, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := d.Play(soon); !errors.Is(err, errDeleted) {
		t.Errorf("Play in a deleted project ended with %v, want errDeleted", err)
	}
}

// Without the rollup pug can't look at the days, so the demo stays unfinished.
func TestBuildNeedsTheRollup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := newSmallShop(t, time.Date(2026, 8, 25, 9, 0, 0, 0, time.UTC))
	if err := s.ch.Exec(t.Context(), "DROP VIEW "+rollup30m.View); err != nil {
		t.Fatal(err)
	}
	if _, err := s.build(t, t.Context(), func(*Lock) {}); err == nil {
		t.Error("the build didn't fail without the rollup")
	}
	if p, kind := s.project(t); kind != pgseed.Building {
		t.Errorf("the demo is %q of kind %d, want one that is being built", p.DisplayName, kind)
	}
}

// A kind of note that pug learns later belongs in the demo's past too.
func TestAllNotes(t *testing.T) {
	v := reflect.ValueOf(allNotes)
	for i := range v.NumField() {
		if !v.Field(i).Bool() {
			t.Errorf("%s is off", v.Type().Field(i).Name)
		}
	}
}

// The worker starts over after every end but its own. Only what somebody should look into is an error in its log.
func TestKeepRunning(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		began, ends := time.Now(), []error{errors.New("boom"), ErrBusy, errDeleted, nil}
		var runs []time.Duration
		keepRunning(ctx, func(context.Context) error {
			runs = append(runs, time.Since(began))
			if len(runs) == len(ends) {
				stop()
			}
			return ends[len(runs)-1]
		})
		if want := []time.Duration{0, 30 * time.Second, time.Minute, 90 * time.Second}; !slices.Equal(runs, want) {
			t.Errorf("the worker ran after %v, want %v", runs, want)
		}
		if took := time.Since(began); took != 90*time.Second {
			t.Errorf("once stopped, the worker ended after %s", took-90*time.Second)
		}
	})
	if errs, warnings := strings.Count(logs.String(), "level=ERROR"), strings.Count(logs.String(), "level=WARN"); errs != 1 || warnings != 2 {
		t.Errorf("%d errors and %d warnings, want 1 and 2:\n%s", errs, warnings, &logs)
	}
}
