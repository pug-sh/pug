package erasure

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"

	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// passAt runs a pass as if at now.
func (f *fixture) passAt(t *testing.T, now time.Time) {
	t.Helper()
	if err := f.svc.Pass(t.Context(), now); err != nil {
		t.Fatalf("Pass at %s: %v", now.Format(time.RFC3339), err)
	}
}

// created reads when a batch was created, which its row checks are scheduled from.
func (f *fixture) created(t *testing.T, batchID string) time.Time {
	t.Helper()
	var at time.Time
	if err := f.pg.PgW.QueryRow(t.Context(), "select create_time from erasure_batches where id = $1", batchID).Scan(&at); err != nil {
		t.Fatalf("read batch %s: %v", batchID, err)
	}
	return at
}

// checkedAt reads when a batch's last scheduled row check ran, zero before the first.
func (f *fixture) checkedAt(t *testing.T, batchID string) time.Time {
	t.Helper()
	var at pgtype.Timestamptz
	if err := f.pg.PgW.QueryRow(t.Context(), "select checked_at from erasure_batches where id = $1", batchID).Scan(&at); err != nil {
		t.Fatalf("read batch %s: %v", batchID, err)
	}
	return at.Time
}

// stopMerges holds every mutation on table unfinished, until startMerges or the test's end.
func (f *fixture) stopMerges(t *testing.T, table string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES "+table); err != nil {
		t.Fatalf("stop merges on %s: %v", table, err)
	}
	t.Cleanup(func() { _ = f.ch.Conn.Exec(context.Background(), "SYSTEM START MERGES "+table) })
}

// connWith opens another connection to the test's ClickHouse database, one that sends setting
// with every query, as a profile or the connection's URL can.
func (f *fixture) connWith(t *testing.T, setting, value string) *chdep.Conn {
	t.Helper()
	u, err := url.Parse(f.ch.URL)
	if err != nil {
		t.Fatalf("parse the ClickHouse URL: %v", err)
	}
	q := u.Query()
	q.Set(setting, value)
	u.RawQuery = q.Encode()
	conn, err := chdep.NewReaderPool(t.Context(), &chdep.Config{URL: u.String()})
	if err != nil {
		t.Fatalf("connect with %s = %s: %v", setting, value, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (f *fixture) startMerges(t *testing.T, table string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(), "SYSTEM START MERGES "+table); err != nil {
		t.Fatalf("start merges on %s: %v", table, err)
	}
}

// unfinished counts the mutations on table that ClickHouse hasn't finished.
func (f *fixture) unfinished(t *testing.T, table string) int {
	t.Helper()
	var n uint64
	if err := f.ch.Conn.QueryRow(t.Context(), `SELECT count() FROM system.mutations
		WHERE database = currentDatabase() AND table = ? AND is_done = 0`, table).Scan(&n); err != nil {
		t.Fatalf("count unfinished mutations: %v", err)
	}
	return int(n)
}

// waitForDeletesOn waits until ClickHouse has finished every mutation on tables.
func (f *fixture) waitForDeletesOn(t *testing.T, tables ...string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		open := 0
		for _, tb := range tables {
			open += f.unfinished(t, tb)
		}
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d deletes on %v still unfinished after 30s", open, tables)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// kill kills a batch's mutations on table, as an operator might, and waits until they are gone.
func (f *fixture) kill(t *testing.T, table, batchID string) {
	t.Helper()
	f.killNamed(t, table, "erasure:"+batchID+":")
}

// killNamed kills the mutations on table whose command holds mk, and waits until they are gone.
func (f *fixture) killNamed(t *testing.T, table, mk string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(),
		"KILL MUTATION WHERE database = currentDatabase() AND table = ? AND position(command, ?) > 0", table, mk); err != nil {
		t.Fatalf("kill the %s mutation: %v", table, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for f.commands(t, table, mk) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the killed %s mutation is still there after 30s", table)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// outcome is what the pass left on a request.
type outcome struct {
	status     string
	completed  bool // completed_at is set
	batchID    string
	doneTables []string
}

func (f *fixture) outcome(t *testing.T, id string) outcome {
	t.Helper()
	var o outcome
	var completedAt pgtype.Timestamptz
	var batchID pgtype.Text
	if err := f.pg.PgW.QueryRow(t.Context(),
		"select status, completed_at, batch_id, done_tables from compliance_requests where id = $1", id,
	).Scan(&o.status, &completedAt, &batchID, &o.doneTables); err != nil {
		t.Fatalf("read request %s: %v", id, err)
	}
	o.completed, o.batchID = completedAt.Valid, batchID.String
	return o
}

// person creates a profile with the external id user-1, in Postgres and in ClickHouse, with the
// alias anon-1, and gives each of the two n events, which give them activity too. With events,
// each of the four tables holds a row of theirs. It returns the profile's id.
func (f *fixture) person(t *testing.T, n int) string {
	t.Helper()
	pid := f.profile(t, "user-1")
	f.chProfile(t, f.projectID, pid)
	f.alias(t, pid, "anon-1")
	if n > 0 {
		f.events(t, "user-1", n)
		f.events(t, "anon-1", n)
	}
	return pid
}

// wantNoRows checks that no table holds a row of the person with profile pid.
func (f *fixture) wantNoRows(t *testing.T, pid string) {
	t.Helper()
	for _, tb := range tables {
		values := []string{"user-1", "anon-1", pid}
		if tb.byProfile {
			values = []string{pid}
		}
		for _, v := range values {
			if n := f.chRows(t, tb, f.projectID, v); n != 0 {
				t.Errorf("%s holds %d rows of %s", tb.name, n, v)
			}
		}
	}
}

// wantCompleted checks that the request is completed, with completed_at set.
func (f *fixture) wantCompleted(t *testing.T, id string) outcome {
	t.Helper()
	o := f.outcome(t, id)
	if o.status != "completed" || !o.completed {
		t.Errorf("request is %s (completed_at set: %t), want completed", o.status, o.completed)
	}
	return o
}

func TestCheckCompletesOnceDeletesFinish(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 2)
	id := f.request(t, text(pid), text("user-1"))
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID

	f.waitForDeletes(t)
	f.passAt(t, f.created(t, b).Add(time.Second))

	f.wantCompleted(t, id)
	f.wantNoRows(t, pid)
	for _, s := range f.statements(t, b) {
		if !s.done {
			t.Errorf("%s statement %d has no done_at", s.table, s.n)
		}
	}
}

// A request whose rows are gone completes at a row check, though a delete of its waits on parts
// that hold other rows.
func TestCheckCompletesFromRowsWhileADeleteWaits(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 0)
	f.events(t, "someone-else", 1) // a part the events delete has to rewrite, so it waits
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	f.passAt(t, f.created(t, b).Add(5*time.Minute))

	f.wantCompleted(t, id)
	f.wantNoRows(t, pid)
	if n := f.unfinished(t, "events"); n != 1 {
		t.Errorf("%d unfinished mutations on events, want the request's one", n)
	}
	for _, s := range f.statements(t, b) {
		if want := s.table != "events"; s.done != want {
			t.Errorf("%s statement %d: done_at set is %t, want %t", s.table, s.n, s.done, want)
		}
	}
}

// Rows written after a request's cut, such as an SDK flushing its queue late, can't hold it open,
// and its deletes don't take them.
func TestLateRowsDoNotHoldARequest(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 0)
	f.events(t, "someone-else", 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	f.events(t, "user-1", 1)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	f.passAt(t, f.created(t, b).Add(5*time.Minute))

	f.wantCompleted(t, id)
	if n := f.chRows(t, eventsTable, f.projectID, "user-1"); n != 1 {
		t.Errorf("%d events of user-1 left, want the late one", n)
	}
}

// A delete that vanished before a pass saw it finish, here killed, leaves rows the request still
// needs deleted, so the request goes into the batch the same pass queues, on every table.
func TestVanishedDeleteWithRowsLeftGoesBackToTheQueue(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 2)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	first := f.outcome(t, id).batchID
	f.kill(t, "events", first)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	// Before the first scheduled check: a vanished delete's rows are checked at once.
	f.passAt(t, f.created(t, first).Add(time.Minute))

	o := f.outcome(t, id)
	if o.status != "processing" || o.batchID == "" || o.batchID == first || len(o.doneTables) != 0 {
		t.Fatalf("request is %s in batch %q, done on %v; want processing in a new batch, done on none",
			o.status, o.batchID, o.doneTables)
	}
	f.wantAllQueued(t, o.batchID, allTables...)

	f.startMerges(t, "events")
	f.waitForDeletes(t)
	f.passAt(t, f.created(t, o.batchID).Add(time.Second))

	f.wantCompleted(t, id)
	f.wantNoRows(t, pid)
}

// A delete that vanished with none of the request's rows left before its cut needs nothing more.
func TestVanishedDeleteWithNoRowsLeftIsDone(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 0)
	f.events(t, "someone-else", 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	f.kill(t, "events", b)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	f.passAt(t, f.created(t, b).Add(time.Minute))

	if o := f.wantCompleted(t, id); o.batchID != b {
		t.Errorf("request completed in batch %q, want %s", o.batchID, b)
	}
}

// One pass completes every request in a batch whose rows are gone, and only those.
func TestCheckCompletesEachRequestWithNoRowsLeft(t *testing.T) {
	f := newFixture(t)
	f.events(t, "user-2", 1)
	gone1 := f.request(t, pgtype.Text{}, text("user-1"))
	left := f.request(t, pgtype.Text{}, text("user-2"))
	gone2 := f.request(t, pgtype.Text{}, text("user-3"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, left).batchID
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profiles")

	f.passAt(t, f.created(t, b).Add(5*time.Minute))

	f.wantCompleted(t, gone1)
	f.wantCompleted(t, gone2)
	if o := f.outcome(t, left); o.status != "processing" {
		t.Errorf("the request with an event left is %s, want processing", o.status)
	}
}

// A request whose delete vanished with its rows left stays in its batch while another of its
// deletes is unfinished, so its identifiers are never in two unfinished deletes at once.
func TestRequeueWaitsForTheRequestsOtherDeletes(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.stopMerges(t, "profiles")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)
	f.kill(t, "events", b)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases")

	f.passAt(t, created.Add(time.Minute))
	if o := f.outcome(t, id); o.batchID != b {
		t.Fatalf("request moved to batch %q while its profiles delete was unfinished, want it in %s", o.batchID, b)
	}

	f.startMerges(t, "profiles")
	f.waitForDeletesOn(t, "profiles")
	f.passAt(t, created.Add(2*time.Minute))
	if o := f.outcome(t, id); o.batchID == b || o.batchID == "" {
		t.Errorf("request is in batch %q, want a new one", o.batchID)
	}
}

func TestRowCheckFollowsTheSchedule(t *testing.T) {
	f := newFixture(t)
	f.events(t, "user-1", 1)
	id := f.request(t, pgtype.Text{}, text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)

	for _, step := range []struct {
		after   time.Duration
		checked time.Duration // when the last check ran, zero for none yet
	}{
		{4 * time.Minute, 0},
		{5 * time.Minute, 5 * time.Minute},
		{6 * time.Minute, 5 * time.Minute},
		{10 * time.Minute, 10 * time.Minute},
	} {
		f.passAt(t, created.Add(step.after))
		want := time.Time{}
		if step.checked > 0 {
			want = created.Add(step.checked)
		}
		if got := f.checkedAt(t, b); !got.Equal(want) {
			t.Errorf("after the pass at %s, checked_at is %s, want %s", step.after, got, want)
		}
	}
	if o := f.outcome(t, id); o.status != "processing" {
		t.Errorf("request is %s, want processing: its events are still there", o.status)
	}
}

// A note can be saved between a request's freeze and its completion, from a chart open since before,
// and an older job froze requests without clearing any. Completing the request clears the chart
// query of each note naming the person, and of no other.
func TestCompletionClearsChartQueriesSavedSinceTheFreeze(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 2)
	id := f.request(t, text(pid), text("user-1"))
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	saved := f.note(t, f.projectID, "anon-1")
	someoneElse := f.note(t, f.projectID, "user-10")

	f.waitForDeletes(t)
	f.passAt(t, f.created(t, b).Add(time.Second))

	f.wantCompleted(t, id)
	if f.hasChartQuery(t, saved) {
		t.Error("a note saved since the freeze keeps its chart query naming the person")
	}
	if !f.hasChartQuery(t, someoneElse) {
		t.Error("a note naming someone else lost its chart query")
	}
}

// The clear goes with the completion: a pass that leaves the request processing leaves the notes
// saved since its freeze as they are.
func TestChartQueriesSavedSinceTheFreezeWaitForCompletion(t *testing.T) {
	f := newFixture(t)
	f.events(t, "user-1", 1)
	id := f.request(t, pgtype.Text{}, text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	saved := f.note(t, f.projectID, "user-1")

	f.passAt(t, f.created(t, b).Add(5*time.Minute))

	if o := f.outcome(t, id); o.status != "processing" {
		t.Fatalf("request is %s, want processing: its events are still there", o.status)
	}
	if !f.hasChartQuery(t, saved) {
		t.Error("a pass that didn't complete the request cleared a note's chart query")
	}
}

// A note saved while the completing transaction runs is either seen by its clear or saved after the
// request completes, which makes it new data ("Late writes" in erasure.md). A note insert held open
// across the completion is under way: the completion waits for it, then clears its chart query.
func TestCompletionWaitsForANoteBeingSaved(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 2)
	id := f.request(t, text(pid), text("user-1"))
	f.passAt(t, time.Now())
	completeAt := f.created(t, f.outcome(t, id).batchID).Add(time.Second)
	f.waitForDeletes(t)

	tx, err := f.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin saving a note: %v", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	note := xid.New().String()
	if _, err := tx.Exec(t.Context(), insertNote, note, f.projectID, "Saving", chartQueryNaming("anon-1")); err != nil {
		t.Fatalf("save a note: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- f.svc.Pass(t.Context(), completeAt) }()
	finished, deadline := false, time.After(time.Minute)
	for waiting := false; !waiting && !finished; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Pass: %v", err)
			}
			finished = true
		case <-deadline:
			t.Fatal("the pass neither finished nor waited for the note being saved")
		case <-time.After(20 * time.Millisecond):
			waiting = f.waitsOnAnnotations(t)
		}
	}
	var waited time.Time
	if err := f.pg.PgW.QueryRow(t.Context(), "select clock_timestamp()").Scan(&waited); err != nil {
		t.Fatalf("read the time: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit the note: %v", err)
	}
	if !finished {
		if err := <-done; err != nil {
			t.Fatalf("Pass: %v", err)
		}
	}

	f.wantCompleted(t, id)
	// `pug cron recordings` erases a chunk that arrived before completed_at, so it must not be when
	// the wait began.
	var covers bool
	if err := f.pg.PgW.QueryRow(t.Context(), "select completed_at > $2 from compliance_requests where id = $1", id, waited).Scan(&covers); err != nil {
		t.Fatalf("read completed_at: %v", err)
	}
	if !covers {
		t.Error("completed_at is before the completion stopped waiting")
	}
	if f.hasChartQuery(t, note) {
		t.Error("a note saved while the request completed keeps its chart query naming the person")
	}
}

// waitsOnAnnotations reports whether a session of this test's database waits for a lock on the notes
// table.
func (f *fixture) waitsOnAnnotations(t *testing.T) bool {
	t.Helper()
	var waiting bool
	if err := f.pg.PgW.QueryRow(t.Context(), `select exists (select 1 from pg_locks
		where database = (select oid from pg_database where datname = current_database())
		  and relation = 'annotations'::regclass and not granted)`).Scan(&waiting); err != nil {
		t.Fatalf("read lock waits: %v", err)
	}
	return waiting
}

// A stored answer can hold a person's id after their events are gone, so a request completes only
// once its project's answers are gone too. While Redis is down it stays open, and ClickHouse has
// nothing left to do for it.
func TestARequestWaitsForItsProjectsStoredAnswers(t *testing.T) {
	f := newFixture(t)
	f.events(t, "user-1", 1)
	f.events(t, "user-2", 1)
	id, other := f.request(t, pgtype.Text{}, text("user-1")), f.request(t, pgtype.Text{}, text("user-2"))
	f.answers.erase = func(string) error {
		t.Error("answers deleted before the events were")
		return nil
	}
	f.passAt(t, time.Now())
	f.waitForDeletes(t)

	down := errors.New("redis is down")
	f.answers.erase = func(string) error { return down }
	if err := f.svc.Pass(t.Context(), time.Now()); !errors.Is(err, down) {
		t.Errorf("Pass = %v, want %v", err, down)
	}
	if got := f.row(t, id).status; got != "processing" {
		t.Errorf("request is %s with its project's answers still stored, want processing", got)
	}

	var erased []string
	f.answers.erase = func(projectID string) error {
		erased = append(erased, projectID)
		if got := f.row(t, id).status; got != "processing" {
			t.Errorf("request is %s before its project's answers are gone, want processing", got)
		}
		return nil
	}
	f.passAt(t, time.Now())
	for _, id := range []string{id, other} {
		if got := f.row(t, id).status; got != "completed" {
			t.Errorf("request is %s, want completed", got)
		}
	}
	if !slices.Equal(erased, []string{f.projectID}) {
		t.Errorf("deleted the answers of %v, want the project's once", erased)
	}
}

func TestEachProjectsAnswersGoAfterItsEvents(t *testing.T) {
	f := newFixture(t)
	second := f.project(t)
	f.events(t, "user-1", 1)
	f.eventsIn(t, second, "user-2", 1)
	f.request(t, pgtype.Text{}, text("user-1"))
	f.requestIn(t, second, pgtype.Text{}, text("user-2"))
	var erased []string
	f.answers.erase = func(projectID string) error {
		erased = append(erased, projectID)
		return nil
	}

	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	f.passAt(t, time.Now())
	if len(erased) > 0 {
		t.Errorf("deleted the answers of %v while their events are still there", erased)
	}

	f.startMerges(t, "events")
	f.waitForDeletes(t)
	erased = nil
	f.passAt(t, time.Now())
	want := []string{f.projectID, second}
	slices.Sort(want)
	slices.Sort(erased)
	if !slices.Equal(erased, want) {
		t.Errorf("deleted the answers of %v, want each project's once: %v", erased, want)
	}
}

// A read with apply_mutations_on_fly on, which a profile or the connection's URL can turn on,
// applies the deletes ClickHouse hasn't finished as it goes, so rows still in the table read as
// gone. It also leaves that answer in the query condition cache, where a later read of the same
// query finds it whatever its own settings. The row check is the proof of erasure, so it reads
// the rows the table holds either way.
func TestRowCheckReadsTheRowsStillThere(t *testing.T) {
	for _, tt := range []struct {
		name string
		pass bool // the pass reads with apply_mutations_on_fly on; else another read of its query does
	}{
		{"the pass reads with apply_mutations_on_fly on", true},
		{"a read with it on cached the rows as gone", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			onFly := f.connWith(t, "apply_mutations_on_fly", "1")
			if tt.pass {
				f.svc = NewService(f.pg.PgW, onFly, f.answers)
			}
			f.events(t, "user-1", 1)
			id := f.request(t, pgtype.Text{}, text("user-1"))
			f.stopMerges(t, "events")
			f.passAt(t, time.Now())
			b := f.outcome(t, id).batchID
			f.waitForDeletesOn(t, "distinct_id_activity_states", "profiles")
			count := func(c *chdep.Conn) uint64 {
				t.Helper()
				var n uint64
				if err := c.QueryRow(t.Context(), "SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?"+
					" SETTINGS use_query_condition_cache = 0", f.projectID, "user-1").Scan(&n); err != nil {
					t.Fatalf("count events: %v", err)
				}
				return n
			}
			if seen, there := count(onFly), count(f.ch.Conn); seen != 0 || there != 1 {
				t.Fatalf("with apply_mutations_on_fly on a read sees %d of the request's events, of %d in the table; "+
					"want 0 of 1, or nothing here hides rows from the row check", seen, there)
			}
			if !tt.pass {
				q, args := built(t, checkQuery(eventsTable, []pair{{f.projectID, "user-1"}}))
				rows, err := onFly.Query(t.Context(), q, args...)
				if err != nil {
					t.Fatalf("check with apply_mutations_on_fly on: %v", err)
				}
				n := 0
				for rows.Next() {
					n++
				}
				if err := rows.Err(); err != nil {
					t.Fatalf("check with apply_mutations_on_fly on: %v", err)
				}
				_ = rows.Close()
				if n != 0 {
					t.Fatalf("the check with apply_mutations_on_fly on found %d identifiers, want none", n)
				}
			}

			f.passAt(t, f.created(t, b).Add(5*time.Minute))

			if o := f.outcome(t, id); o.status != "processing" || slices.Contains(o.doneTables, "events") {
				t.Errorf("request is %s, done on %v; want processing and not done on events, where its event is still there",
					o.status, o.doneTables)
			}
		})
	}
}

func TestStalledBatchIsReported(t *testing.T) {
	f := newFixture(t)
	f.events(t, "user-1", 1)
	id := f.request(t, pgtype.Text{}, text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profiles")
	f.passAt(t, created.Add(23*time.Hour))

	err := f.svc.Pass(t.Context(), created.Add(25*time.Hour))

	if err == nil || !strings.Contains(err.Error(), b) || !strings.Contains(err.Error(), "events") {
		t.Errorf("Pass = %v, want an error naming batch %s and events", err, b)
	}
}

// A table a row check found a request done on stays done at later passes, which don't check it
// again.
func TestDoneTablesCarryOverPasses(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 0)
	f.events(t, "someone-else", 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.stopMerges(t, "profiles")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases")

	f.passAt(t, created.Add(5*time.Minute))
	if o := f.outcome(t, id); o.status != "processing" || !slices.Contains(o.doneTables, "events") || slices.Contains(o.doneTables, "profiles") {
		t.Fatalf("after the check, request is %s, done on %v; want processing, done on events, not on profiles", o.status, o.doneTables)
	}

	// Not a check point, and the events delete is still unfinished.
	f.startMerges(t, "profiles")
	f.waitForDeletesOn(t, "profiles")
	f.passAt(t, created.Add(6*time.Minute))

	f.wantCompleted(t, id)
}

// A row check waits until each of a request's statements on a table is queued: until then the
// request has no cut there, and its rows are still to be deleted.
func TestRowCheckWaitsForEveryStatementQueued(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)
	// As if the pass that formed the batch had failed before it recorded its events statement
	// queued.
	if _, err := f.pg.PgW.Exec(t.Context(),
		"update erasure_statements set queued_at = null where batch_id = $1 and table_name = 'events'", b,
	); err != nil {
		t.Fatalf("unqueue the events statement: %v", err)
	}
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	f.passAt(t, created.Add(5*time.Minute))
	if o := f.outcome(t, id); o.status != "processing" || slices.Contains(o.doneTables, "events") {
		t.Fatalf("request is %s, done on %v; want processing, not done on events, whose statement was not queued",
			o.status, o.doneTables)
	}
	// The pass queued it again, after its check.
	for _, s := range f.statements(t, b) {
		if !s.queued {
			t.Errorf("%s statement %d is not queued", s.table, s.n)
		}
	}

	f.startMerges(t, "events")
	f.waitForDeletes(t)
	f.passAt(t, created.Add(6*time.Minute))
	f.wantCompleted(t, id)
	f.wantNoRows(t, pid)
}

// A request a pass takes out of a batch over a day old leaves that batch: its batch is the new one,
// so the pass reports no stall.
func TestRequeueLeavesNoStalledBatch(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "events")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	f.kill(t, "events", b)
	f.waitForDeletesOn(t, "distinct_id_activity_states", "profile_aliases", "profiles")

	f.passAt(t, f.created(t, b).Add(25*time.Hour))

	if o := f.outcome(t, id); o.batchID == "" || o.batchID == b {
		t.Errorf("request is in batch %q, want a new one", o.batchID)
	}
}

// distinct_id_activity_states has no insert_time, so there any row of the request holds it, until
// its delete finishes.
func TestActivityRowsHoldARequest(t *testing.T) {
	f := newFixture(t)
	pid := f.person(t, 1)
	id := f.request(t, text(pid), text("user-1"))
	f.stopMerges(t, "distinct_id_activity_states")
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	created := f.created(t, b)
	f.waitForDeletesOn(t, "events", "profile_aliases", "profiles")

	f.passAt(t, created.Add(5*time.Minute))
	if o := f.outcome(t, id); o.status != "processing" || slices.Contains(o.doneTables, "distinct_id_activity_states") {
		t.Fatalf("request is %s, done on %v; want processing, not done on distinct_id_activity_states", o.status, o.doneTables)
	}

	f.startMerges(t, "distinct_id_activity_states")
	f.waitForDeletes(t)
	f.passAt(t, created.Add(6*time.Minute))
	f.wantCompleted(t, id)
	f.wantNoRows(t, pid)
}

// A request in a batch has a statement there, which Postgres holds it to. One with none has
// nothing a pass could see done or check, so it is done on no table and its batch is reported as
// stalled, rather than a pass completing an erasure that deleted nothing.
func TestRequestWithNoStatementsIsDoneNowhere(t *testing.T) {
	r := &batchedRequest{id: "r1", projectID: "p1", profileID: "pr1", ids: []string{"a"}, batch: &batch{id: batchB1},
		done: map[string]bool{}}
	for _, tb := range tables {
		if o := r.on(tb, map[statementID]*statementState{}); o.done || o.queued {
			t.Errorf("on %s: done %v, queued %v; want neither", tb.name, o.done, o.queued)
		}
	}
}
