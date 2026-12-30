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

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/testing/protocmp"

	seed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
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
	ch           *chdb.Conn
	pg           *pgxpool.Pool
	now          time.Time
	start        time.Time     // of the history, in the month that now is in
	months       int           // what the next build asks for
	step, settle time.Duration // the next lock's

	query func()                                                // called ahead of each query of pug's rules
	send  func(inTime context.Context, send func() error) error // sends each insert of events

	story     *seed.Stream // the script's, played by checkEvents alone
	ids       []string     // of the events that it has played so far
	strangers int          // how many events others have sent
}

func newSmallShop(t *testing.T, now time.Time) *smallShop {
	t.Helper()
	s := &smallShop{pg: testutil.SetupPostgres(t).PgW, now: now, start: seed.HistoryStart(now, 0), step: stepTime}
	s.ch = &chdb.Conn{Conn: shopConn{Conn: testutil.SetupClickHouse(t).Conn.Conn, s: s}}
	return s
}

// shopConn is a shop's connection to ClickHouse, with the test in between.
type shopConn struct {
	driver.Conn
	s *smallShop
}

func (c shopConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if c.s.query != nil {
		c.s.query()
	}
	return c.Conn.Query(ctx, query, args...)
}

func (c shopConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	send := c.s.send
	if send == nil || query != chq.EventsInsertStmt {
		return c.Conn.PrepareBatch(ctx, query, opts...)
	}
	b, err := c.Conn.PrepareBatch(context.WithoutCancel(ctx), query, opts...) // so that the test can send it after ctx is done
	if err != nil {
		return nil, err
	}
	return shopBatch{Batch: b, send: func() error { return send(ctx, b.Send) }}, nil
}

type shopBatch struct {
	driver.Batch
	send func() error
}

func (b shopBatch) Send() error { return b.send() }

const smallSize = 0.1

// project finds the demo as each start does, and tells whether it is finished. No start may create a second one beside it.
func (s *smallShop) project(t *testing.T) (_ dbread.Project, finished bool) {
	t.Helper()
	p, finished, err := pgseed.SeedAccount(t.Context(), s.pg)
	if err != nil {
		t.Fatal(err)
	}
	var live int
	if err := s.pg.QueryRow(t.Context(), "select count(*) from projects where deletion_time is null").Scan(&live); err != nil || live != 1 {
		t.Fatalf("there are %d projects (err %v), want one", live, err)
	}
	return p, finished
}

// take takes the lock, for which the last one's connection has to end first.
func (s *smallShop) take(t *testing.T) *Lock {
	t.Helper()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		l, err := TakeLock(t.Context(), s.pg)
		if err == nil {
			l.step, l.settle = s.step, s.settle
			return l
		}
		if !errors.Is(err, ErrBusy) || time.Since(start) > 10*time.Second {
			t.Fatal(err)
		}
	}
}

// lose has Postgres end the lock's connection.
func (s *smallShop) lose(t *testing.T, l *Lock) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), "select pg_terminate_backend($1, 10000)", l.conn.PgConn().PID()); err != nil {
		t.Error(err)
	}
}

// build runs Build as a process of its own would. before is called ahead of the first day, of each day of the history, and of the end.
func (s *smallShop) build(t *testing.T, ctx context.Context, before func(*Lock)) (*Demo, error) {
	t.Helper()
	lock := s.take(t)
	p, finished := s.project(t)
	d, err := Build(ctx, lock, s.pg, s.ch, p, finished, BuildOptions{Months: s.months, size: smallSize, now: func() time.Time {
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

// written is up to when the last run says that it wrote the script. It is zero before the first.
func (s *smallShop) written(t *testing.T, projectID string) time.Time {
	t.Helper()
	_, at, err := pgseed.DemoProgress(t.Context(), s.pg, projectID)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// strangerSends stores an event of somebody who has the project's public key. Its id is a UUID of version 5, as the script's are.
func (s *smallShop) strangerSends(t *testing.T, projectID string, at time.Time) {
	t.Helper()
	s.strangers++
	id := uuid.NewSHA1(uuid.Nil, []byte(at.String())).String()
	if err := s.ch.Exec(t.Context(), `
		INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time)
		VALUES (?, ?, 'stranger', 'page_view', ?, fromUnixTimestamp64Milli(?))`, id, projectID, id, at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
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
	if err := s.ch.QueryRow(t.Context(), `
		SELECT groupArray(toString(event_id)) FROM events WHERE project_id = ? AND distinct_id != 'stranger'`, projectID).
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
		Scan(&counted); err != nil || counted != uint64(len(s.ids)+s.strangers) {
		t.Errorf("the rollup counts %d events (err %v), want %d and %d of strangers", counted, err, len(s.ids), s.strangers)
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

// TestBuild builds the demo in four runs. The first two are stopped, and the third loses its lock. What somebody removes in between stays
// removed, and a stranger's events change nothing. A fifth run goes on later.
func TestBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, s := t.Context(), newSmallShop(t, time.Date(2026, 9, 4, 9, 0, 0, 0, time.UTC))
	day := func(n int) time.Time { return s.start.AddDate(0, 0, n) }
	pastDay := func(n int) bool { return s.newest(t).After(day(n).Add(time.Hour)) }
	p, _ := s.project(t)
	s.strangerSends(t, p.ID, day(-40))
	forReleases := func() bool { // whether the releases job looks at the demo
		t.Helper()
		ids, err := dbread.New(s.pg).ListReleaseProjects(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(ids, p.ID)
	}

	// The first run ends when day 7 is written and pug hasn't looked at it yet.
	first, stop := context.WithCancel(ctx)
	defer stop()
	s.query = func() {
		if pastDay(7) {
			stop()
		}
	}
	if _, err := s.build(t, first, func(*Lock) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a build that was stopped ended with %v", err)
	}
	s.query = nil
	if _, finished := s.project(t); finished || !s.written(t, p.ID).Equal(day(8)) {
		t.Errorf("stopped after day 7, the demo is finished: %t, and written up to %s", finished, s.written(t, p.ID))
	}
	if forReleases() {
		t.Error("the releases job looks at a demo that is being built")
	}
	goalsOf := goals.NewService(s.pg, nil)
	saved, err := goalsOf.List(ctx, p.ID)
	if err != nil || len(saved) != 3 {
		t.Fatalf("the demo has %d goals (err %v), want 3", len(saved), err)
	}
	if err := goalsOf.Delete(ctx, p.ID, saved[0].ID, saved[0].Version); err != nil {
		t.Fatal(err)
	}

	// The second run makes up for that. A website sent people on day 7, who have time to sign up until day 8.
	s.months = 1 // too late: the history has its start
	second, stop := context.WithCancel(ctx)
	defer stop()
	if _, err := s.build(t, second, func(*Lock) {
		if hasNote(s.notes(t, p.ID), "from reddit.com") {
			stop()
		}
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a build that was stopped ended with %v", err)
	}
	if notes, at := s.notes(t, p.ID), s.written(t, p.ID); !hasNote(notes, "from reddit.com", " so far") || !at.Equal(day(8)) {
		t.Errorf("written up to %s, want a note before day 8 on how the website's visitors do so far: %v", at, notes)
	}

	_, err = s.build(t, ctx, func(l *Lock) {
		if pastDay(9) {
			s.lose(t, l)
		}
	})
	if at := s.newest(t); err == nil || !at.Before(day(10)) {
		t.Fatalf("without its lock the build ended with %v, and events up to %s, want none from day 10 on", err, at)
	}
	// The sale of day 10 has just begun when its note is removed.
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
	p, finished := s.project(t)
	if !finished || p.DisplayName != "Pug & Pals" || !p.CreateTime.Time.Equal(s.start) {
		t.Errorf("the demo is %q, finished: %t, created %s", p.DisplayName, finished, p.CreateTime.Time)
	}
	if !forReleases() {
		t.Error("the releases job leaves out a finished demo")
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
	s.strangerSends(t, p.ID, s.now.Add(-time.Hour))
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
	for began := time.Now(); s.written(t, p.ID).Before(s.now) && time.Since(began) < 30*time.Second; {
		time.Sleep(20 * time.Millisecond)
	}
	stopPlaying()
	if err := <-played; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("Play ended with %v once it was stopped", err)
	}
	if at := s.written(t, p.ID); !at.Equal(s.now) {
		t.Errorf("Play wrote up to %s, want %s", at, s.now)
	}
	s.checkEvents(t, p.ID)
	if p, finished := s.project(t); !finished || p.DisplayName != "Our shop" || !p.CreateTime.Time.Equal(s.start) {
		t.Errorf("later the demo is %q, finished: %t, created %s", p.DisplayName, finished, p.CreateTime.Time)
	}

	if _, err := projects.NewService(s.pg, s.pg, nil).DeleteProjectByOperator(ctx, p.ID, "test"); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(time.Hour)
	d.lock.Close(ctx) // stopped in the middle of a query, its connection ends
	d.lock = s.take(t)
	defer d.lock.Close(ctx)
	soon, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := d.Play(soon); !errors.Is(err, errDeleted) {
		t.Errorf("Play in a deleted project ended with %v, want errDeleted", err)
	}
}

// Whoever loses the lock writes nothing more, whenever that happens, and the next run makes up for it.
func TestBuildLosesItsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, s := t.Context(), newSmallShop(t, time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)) // the first day is over
	p, _ := s.project(t)
	var lock *Lock
	fails := func(ctx context.Context, when string, before func()) {
		t.Helper()
		if _, err := s.build(t, ctx, func(l *Lock) { lock = l; before() }); err == nil {
			t.Errorf("a build that lost its lock %s didn't fail", when)
		}
	}

	fails(ctx, "before it began", func() { s.lose(t, lock) })
	if saved, err := goals.NewService(s.pg, nil).List(ctx, p.ID); err != nil || len(saved) != 0 || !s.written(t, p.ID).IsZero() {
		t.Errorf("it left %d goals (err %v), and says that it wrote up to %s", len(saved), err, s.written(t, p.ID))
	}

	s.send = func(_ context.Context, send func() error) error {
		defer s.lose(t, lock)
		return send()
	}
	fails(ctx, "after an insert", func() {})
	if at := s.written(t, p.ID); !at.Equal(s.start) {
		t.Errorf("it says that it wrote up to %s, want %s", at, s.start)
	}

	// This one's insert arrives when its time is up. By then the next run has the lock, and loses it when it has only to finish the demo.
	first, stop := context.WithCancel(ctx)
	defer stop()
	s.step = 3 * time.Second
	s.send = func(inTime context.Context, send func() error) error {
		arrived := make(chan error, 1)
		go func() {
			<-inTime.Done()
			arrived <- send()
		}()
		s.lose(t, lock)
		s.send, s.step, s.settle = nil, stepTime, 4*time.Second
		fails(ctx, "before the end", func() {
			if s.newest(t).After(s.now.Add(-time.Hour)) {
				s.lose(t, lock)
			}
		})
		stop()
		return errors.Join(<-arrived, inTime.Err())
	}
	fails(first, "during an insert", func() {})
	if _, finished := s.project(t); finished || s.send != nil {
		t.Errorf("the demo is finished: %t, want one that is being built, after an insert that arrived late", finished)
	}

	s.settle = 0
	d, err := s.build(t, ctx, func(*Lock) {})
	if err != nil {
		t.Fatal(err)
	}
	d.lock.Close(ctx)
	s.checkEvents(t, p.ID)
	if _, finished := s.project(t); !finished {
		t.Error("the demo isn't finished")
	}

	// All that this demo lacks is its ideas. It goes on without them, until it has something to write.
	if _, err := s.pg.Exec(ctx, "delete from ideas"); err != nil {
		t.Fatal(err)
	}
	if d, err = s.build(t, ctx, func(l *Lock) { s.lose(t, l) }); err != nil {
		t.Fatalf("a finished demo that can't have its ideas doesn't go on: %v", err)
	}
	if n := s.ideas(t, p.ID); n != 0 {
		t.Errorf("without the lock it wrote down %d ideas", n)
	}
	s.now = s.now.Add(time.Minute)
	inTime, done := context.WithTimeout(ctx, time.Minute)
	defer done()
	if err := d.Play(inTime); err == nil {
		t.Error("it plays on without the lock")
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
	if p, finished := s.project(t); finished {
		t.Errorf("the demo is %q and finished, want one that is being built", p.DisplayName)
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
