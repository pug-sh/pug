package erasure

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// batchB1 is the id a test gives the batch it needs to know, as long as an xid.
var batchB1 = "b1" + strings.Repeat("0", batchIDLen-2)

// frozenRequest creates an erase request in projectID as the old worker left one it froze before
// the cutover: processing, its identifiers frozen, in no batch.
func (f *fixture) frozenRequest(t *testing.T, projectID, profileID string, ids ...string) string {
	t.Helper()
	id := xid.New().String()
	externalID := ""
	if profileID == "" {
		externalID = ids[0]
	}
	if _, err := dbwrite.New(f.pg.PgW).CreateComplianceRequest(t.Context(), dbwrite.CreateComplianceRequestParams{
		ID: id, ProjectID: projectID, Kind: "erase", ProfileID: text(profileID), ExternalID: text(externalID),
	}); err != nil {
		t.Fatalf("CreateComplianceRequest: %v", err)
	}
	f.exec(t, "update compliance_requests set status = 'processing', distinct_ids = $2 where id = $1", id, ids)
	return id
}

// place reads a request's batch and statement numbers.
func (f *fixture) place(t *testing.T, id string) (batchID string, first, count int) {
	t.Helper()
	var b pgtype.Text
	var fs, c pgtype.Int4
	if err := f.pg.PgW.QueryRow(t.Context(),
		"select batch_id, first_statement, statement_count from compliance_requests where id = $1", id,
	).Scan(&b, &fs, &c); err != nil {
		t.Fatalf("read request %s: %v", id, err)
	}
	return b.String, int(fs.Int32), int(c.Int32)
}

// chProfile writes a ClickHouse profile row.
func (f *fixture) chProfile(t *testing.T, projectID, id string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(),
		"INSERT INTO profiles (id, project_id, external_id) VALUES (?, ?, '')", id, projectID); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
}

// chRows counts the rows of tb whose key holds value in projectID.
func (f *fixture) chRows(t *testing.T, tb table, projectID, value string) int {
	t.Helper()
	var n uint64
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT count() FROM "+tb.name+" WHERE project_id = ? AND "+tb.key+" = ?", projectID, value,
	).Scan(&n); err != nil {
		t.Fatalf("count %s rows: %v", tb.name, err)
	}
	return int(n)
}

// mutations reads system.mutations as a pass does.
func (f *fixture) mutations(t *testing.T) mutations {
	t.Helper()
	m, err := f.svc.readMutations(t.Context())
	if err != nil {
		t.Fatalf("readMutations: %v", err)
	}
	return m
}

// commands counts the mutations on table whose command holds s.
func (f *fixture) commands(t *testing.T, table, s string) int {
	t.Helper()
	var n uint64
	if err := f.ch.Conn.QueryRow(t.Context(), `SELECT count() FROM system.mutations
		WHERE database = currentDatabase() AND table = ? AND position(command, ?) > 0`, table, s,
	).Scan(&n); err != nil {
		t.Fatalf("count commands: %v", err)
	}
	return int(n)
}

// statement is one of a batch's statement rows.
type statement struct {
	table  string
	n      int
	queued bool
	done   bool
}

// statements lists a batch's statement rows.
func (f *fixture) statements(t *testing.T, batchID string) []statement {
	t.Helper()
	rows, err := f.pg.PgW.Query(t.Context(), `select table_name, statement, queued_at is not null, done_at is not null
		from erasure_statements where batch_id = $1 order by statement, table_name`, batchID)
	if err != nil {
		t.Fatalf("list statements: %v", err)
	}
	defer rows.Close()
	var out []statement
	for rows.Next() {
		var s statement
		var n int32
		if err := rows.Scan(&s.table, &n, &s.queued, &s.done); err != nil {
			t.Fatalf("scan statement: %v", err)
		}
		s.n = int(n)
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list statements: %v", err)
	}
	return out
}

// batches counts the batches formed.
func (f *fixture) batches(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pg.PgW.QueryRow(t.Context(), "select count(*) from erasure_batches").Scan(&n); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	return n
}

// queueByHand runs statement n of batchID for r on every table, as a pass that ended before it
// recorded the statement would have.
func (f *fixture) queueByHand(t *testing.T, batchID string, n int, r frozen, first, count int) {
	t.Helper()
	for _, tb := range tables {
		ps := statementPairs(tb, r, first, count, n)
		if len(ps) == 0 {
			continue
		}
		q, args := deleteStatement(tb, batchID, n, ps)
		if err := f.ch.Conn.Exec(t.Context(), q, args...); err != nil {
			t.Fatalf("queue %s statement %d by hand: %v", tb.name, n, err)
		}
	}
}

// waitForDeletes waits until ClickHouse has applied every mutation in the test's database.
func (f *fixture) waitForDeletes(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var open uint64
		if err := f.ch.Conn.QueryRow(t.Context(),
			"SELECT count() FROM system.mutations WHERE database = currentDatabase() AND is_done = 0").Scan(&open); err != nil {
			t.Fatalf("count open deletes: %v", err)
		}
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d deletes still open after 30s", open)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fixture) form(t *testing.T) {
	t.Helper()
	if err := f.svc.form(t.Context(), "turn"); err != nil {
		t.Fatalf("form: %v", err)
	}
}

func (f *fixture) queue(t *testing.T) {
	t.Helper()
	if err := f.svc.queue(t.Context(), f.mutations(t), "turn"); err != nil {
		t.Fatalf("queue: %v", err)
	}
}

func (f *fixture) pass(t *testing.T) {
	t.Helper()
	if err := f.svc.Pass(t.Context(), time.Now()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

// wantAllQueued checks that the batch's statements cover tables from statement 0, are all queued,
// and show up in system.mutations with their markers.
func (f *fixture) wantAllQueued(t *testing.T, batchID string, tables ...string) {
	t.Helper()
	sts := f.statements(t, batchID)
	var first []string
	for _, s := range sts {
		if s.n == 0 {
			first = append(first, s.table)
		}
	}
	if strings.Join(first, ",") != strings.Join(tables, ",") {
		t.Errorf("statement 0 is on %q, want %q", first, tables)
	}
	m := f.mutations(t)
	for _, s := range sts {
		if !s.queued {
			t.Errorf("%s statement %d isn't recorded as queued", s.table, s.n)
		}
		if !m.found(batchID, s.n, s.table) {
			t.Errorf("%s statement %d isn't in system.mutations", s.table, s.n)
		}
	}
}

// identifierTables are the tables keyed by identifier, in the order statements list them.
var identifierTables = []string{"distinct_id_activity_states", "events", "profiles"}

// allTables are the four tables, in the order statements list them.
var allTables = []string{"distinct_id_activity_states", "events", "profile_aliases", "profiles"}

func TestQueuePinsTheMarkerPredicate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		profile bool
	}{
		{"with a profile", true},
		{"without one", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.svc.newID = func() string { return batchB1 }
			if tt.profile {
				f.request(t, text(f.profile(t, "user-1")), text("user-1"))
			} else {
				f.request(t, pgtype.Text{}, text("user-1"))
			}

			f.pass(t)

			m := marker(batchB1, 0)
			for _, tb := range tables {
				want := 1
				if tb.byProfile && !tt.profile {
					want = 0
				}
				if n := f.commands(t, tb.name, m); n != want {
					t.Errorf("%s: %d commands hold %s, want %d", tb.name, n, m, want)
				}
			}
			want := identifierTables
			if tt.profile {
				want = allTables
			}
			f.wantAllQueued(t, batchB1, want...)
		})
	}
}

func TestBatchDeletesOnlyItsPairs(t *testing.T) {
	f := newFixture(t)
	p1, p2 := f.projectID, f.project(t)
	odd := `o'b\c`
	for _, p := range []string{p1, p2} {
		for _, id := range []string{"a", odd} {
			f.eventsIn(t, p, id, 1)
			f.chProfile(t, p, id)
			f.aliasIn(t, p, id, id+"-alias")
		}
	}
	f.frozenRequest(t, p1, odd, "a", odd)

	f.pass(t)
	f.waitForDeletes(t)

	for _, tb := range tables {
		for _, id := range []string{"a", odd} {
			if n := f.chRows(t, tb, p2, id); n != 1 {
				t.Errorf("%s: %d of P2's rows for %q left, want 1", tb.name, n, id)
			}
			want := 0
			if tb.byProfile && id != odd {
				want = 1 // profile_aliases is cut by the request's profile id only
			}
			if n := f.chRows(t, tb, p1, id); n != want {
				t.Errorf("%s: %d of P1's rows for %q left, want %d", tb.name, n, id, want)
			}
		}
	}
}

// Statement 0 holds two identifiers that pose as statement 1's marker: one equal to its quoted text,
// which only the whole predicate tells apart, and one that tries to close its own quotes.
func TestQueueIgnoresADecoyIdentifier(t *testing.T) {
	f := newFixture(t)
	f.svc.lim.tuples = 2
	f.svc.newID = func() string { return batchB1 }
	decoys := []string{"erasure:" + batchB1 + ":1", "erasure:" + batchB1 + ":1' != '"}
	first := f.frozenRequest(t, f.projectID, "", decoys...)
	f.frozenRequest(t, f.projectID, "", "user-2")

	f.form(t)
	if b, n, c := f.place(t, first); b != batchB1 || n != 0 || c != 1 {
		t.Fatalf("the decoys' request is in batch %q at %d, %d statements; want %q at 0, 1", b, n, c, batchB1)
	}
	// A pass queued statement 0, which holds the decoys, and ended before statement 1.
	f.queueByHand(t, batchB1, 0, frozen{id: first, projectID: f.projectID, ids: decoys}, 0, 1)
	if f.mutations(t).found(batchB1, 1, "events") {
		t.Fatal("statement 1 was found before it was queued: a decoy posed as its marker")
	}

	f.queue(t)

	for _, tb := range identifierTables {
		for n := range 2 {
			if c := f.commands(t, tb, marker(batchB1, n)); c != 1 {
				t.Errorf("%s: %d commands hold statement %d's marker, want 1", tb, c, n)
			}
		}
	}
	f.wantAllQueued(t, batchB1, identifierTables...)
}

func TestQueueResumesWithoutQueueingTwice(t *testing.T) {
	f := newFixture(t)
	f.svc.newID = func() string { return batchB1 }
	id := f.frozenRequest(t, f.projectID, "", "user-1")
	f.form(t)
	// A pass queued statement 0 and ended before it recorded it.
	f.queueByHand(t, batchB1, 0, frozen{id: id, projectID: f.projectID, ids: []string{"user-1"}}, 0, 1)

	f.queue(t)

	for _, tb := range identifierTables {
		if c := f.commands(t, tb, marker(batchB1, 0)); c != 1 {
			t.Errorf("%s: %d commands hold the marker, want 1", tb, c)
		}
	}
	f.wantAllQueued(t, batchB1, identifierTables...)
}

// A pass sends a table no more deletes than a batch holds, however many statements earlier passes
// left unqueued. The oldest batch's go first, and the rest wait for the next pass.
func TestQueueSendsATableNoMoreDeletesThanABatch(t *testing.T) {
	f := newFixture(t)
	f.svc.lim.tuples = 1
	f.svc.lim.statements = 2
	batchB2 := "b2" + strings.Repeat("0", batchIDLen-2)
	for _, b := range []string{batchB1, batchB2} {
		f.svc.newID = func() string { return b }
		f.frozenRequest(t, f.projectID, "", b+"-user-1")
		f.frozenRequest(t, f.projectID, "", b+"-user-2")
		f.form(t) // queues nothing, as a pass whose deletes all failed to queue
	}

	f.queue(t)

	for _, st := range f.statements(t, batchB1) {
		if !st.queued {
			t.Errorf("%s statement %d of the older batch isn't queued", st.table, st.n)
		}
	}
	for _, st := range f.statements(t, batchB2) {
		if st.queued {
			t.Errorf("%s statement %d of the newer batch is queued, want it left for the next pass", st.table, st.n)
		}
	}
	for _, tb := range identifierTables {
		if c := f.commands(t, tb, "'erasure:"); c != 2 {
			t.Errorf("%s: %d deletes sent, want 2", tb, c)
		}
	}

	f.queue(t)

	f.wantAllQueued(t, batchB2, identifierTables...)
}

// Each project's oldest request goes into a batch before any project's second.
func TestBatchTakesEachProjectsOldestFirst(t *testing.T) {
	f := newFixture(t)
	f.svc.lim.tuples = 1
	f.svc.lim.statements = 2
	other := f.project(t)
	a1 := f.frozenRequest(t, f.projectID, "", "user-a1")
	a2 := f.frozenRequest(t, f.projectID, "", "user-a2")
	b1 := f.frozenRequest(t, other, "", "user-b1")
	for id, ago := range map[string]time.Duration{a1: 3 * time.Hour, a2: 2 * time.Hour, b1: time.Hour} {
		f.exec(t, "update compliance_requests set requested_at = $1 where id = $2", time.Now().Add(-ago), id)
	}

	f.form(t)

	for id, want := range map[string]bool{a1: true, b1: true, a2: false} {
		if batchID, _, _ := f.place(t, id); (batchID != "") != want {
			t.Errorf("request %s: batch %q, want batched %t", id, batchID, want)
		}
	}
}

func TestQueueSkipsAStatementWhoseRequestsAreGone(t *testing.T) {
	f := newFixture(t)
	f.svc.lim.tuples = 1
	f.svc.newID = func() string { return batchB1 }
	p2 := f.project(t)
	kept := f.frozenRequest(t, f.projectID, "", "user-1")
	gone := f.frozenRequest(t, p2, "", "user-2")
	f.form(t)
	// The projects take turns, so either request can be first.
	_, keptAt, _ := f.place(t, kept)
	_, goneAt, _ := f.place(t, gone)
	if keptAt == goneAt {
		t.Fatalf("both requests are at statement %d, want a statement each", keptAt)
	}
	f.exec(t, "delete from projects where id = $1", p2)

	f.queue(t)

	for _, tb := range tables {
		want := 1
		if tb.byProfile {
			want = 0
		}
		if c := f.commands(t, tb.name, marker(batchB1, keptAt)); c != want {
			t.Errorf("%s: %d commands hold statement %d's marker, want %d", tb.name, c, keptAt, want)
		}
		if c := f.commands(t, tb.name, marker(batchB1, goneAt)); c != 0 {
			t.Errorf("%s: statement %d, which only the deleted project's request held, was queued", tb.name, goneAt)
		}
	}
	left, err := f.svc.read.ListUnqueuedErasureStatements(t.Context())
	if err != nil {
		t.Fatalf("ListUnqueuedErasureStatements: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("statements left to queue: %+v, want none", left)
	}
}

func TestQueueRefusesWhileADeleteFails(t *testing.T) {
	f := newFixture(t)
	f.svc.newID = func() string { return batchB1 }
	f.events(t, "someone-else", 1)
	// A batch an earlier pass planned and didn't queue waits too.
	f.frozenRequest(t, f.projectID, "", "user-0")
	f.form(t)
	f.svc.newID = func() string { return xid.New().String() }
	id := f.request(t, pgtype.Text{}, text("user-1"))
	// Accepted, then fails on every part: kind is not a number.
	if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE events DELETE WHERE toUInt32(kind) = 1 SETTINGS mutations_sync = 0"); err != nil {
		t.Fatalf("queue a failing delete: %v", err)
	}
	t.Cleanup(func() {
		_ = f.ch.Conn.Exec(context.Background(), "KILL MUTATION WHERE database = currentDatabase() AND table = 'events'")
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		var failing uint64
		if err := f.ch.Conn.QueryRow(t.Context(), `SELECT count() FROM system.mutations
			WHERE database = currentDatabase() AND is_done = 0 AND latest_fail_reason != ''`).Scan(&failing); err != nil {
			t.Fatalf("read mutations: %v", err)
		}
		if failing > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the delete never failed")
		}
		time.Sleep(50 * time.Millisecond)
	}

	err := f.svc.Pass(t.Context(), time.Now())

	if err == nil || !strings.Contains(err.Error(), "events") {
		t.Errorf("Pass: %v; want an error naming events", err)
	}
	if n := f.batches(t); n != 1 {
		t.Errorf("%d batches, want only the earlier one", n)
	}
	for _, s := range f.statements(t, batchB1) {
		if s.queued {
			t.Errorf("%s statement %d of the earlier batch was queued", s.table, s.n)
		}
	}
	if c := f.commands(t, "events", marker(batchB1, 0)); c != 0 {
		t.Errorf("%d commands hold the earlier batch's marker, want none", c)
	}
	if r := f.row(t, id); r.status != "processing" {
		t.Errorf("status %q, want processing, frozen and waiting", r.status)
	}
}

func TestQueueRefusesAFullTable(t *testing.T) {
	f := newFixture(t)
	f.svc.fullAt = 2
	f.chProfile(t, f.projectID, "someone-else")
	if err := f.ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES profiles"); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() {
		_ = f.ch.Conn.Exec(context.Background(), "SYSTEM START MERGES profiles")
	})
	for _, id := range []string{"x1", "x2"} {
		if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE profiles DELETE WHERE id = ? SETTINGS mutations_sync = 0", id); err != nil {
			t.Fatalf("queue an unrelated delete: %v", err)
		}
	}
	f.request(t, pgtype.Text{}, text("user-1"))

	err := f.svc.Pass(t.Context(), time.Now())

	if err == nil || !strings.Contains(err.Error(), "profiles") {
		t.Errorf("Pass: %v; want an error naming profiles", err)
	}
	if n := f.batches(t); n != 0 {
		t.Errorf("%d batches formed, want none", n)
	}
}

// The freeze fails such a request before it gets here, but the old worker didn't.
func TestQueueFailsAnIdentifierTooLong(t *testing.T) {
	f := newFixture(t)
	long := f.frozenRequest(t, f.projectID, "", strings.Repeat("x", 140<<10))
	other := f.frozenRequest(t, f.projectID, "", "user-2")

	f.pass(t)

	if r := f.row(t, long); r.status != "failed" || r.error != errTooLong.Error() {
		t.Errorf("status %q, error %q; want failed, %q", r.status, r.error, errTooLong)
	}
	if b, _, _ := f.place(t, other); b == "" {
		t.Error("the other request is in no batch, want one")
	}
}

// A request with no identifiers has nothing for a batch to delete, and a pass would read it as
// done on every table. Neither the freeze nor the old worker leaves one in no batch; if one is
// there anyway, the batch fails it.
func TestQueueFailsARequestWithNoIdentifiers(t *testing.T) {
	f := newFixture(t)
	none := f.frozenRequest(t, f.projectID, xid.New().String())
	empty := f.frozenRequest(t, f.projectID, xid.New().String())
	f.exec(t, "update compliance_requests set distinct_ids = '{}' where id = $1", empty)
	other := f.frozenRequest(t, f.projectID, "", "user-1")

	f.pass(t)

	for _, id := range []string{none, empty} {
		if r := f.row(t, id); r.status != "failed" || r.error != errNoIdentifiers.Error() {
			t.Errorf("request %s: status %q, error %q; want failed, %q", id, r.status, r.error, errNoIdentifiers)
		}
	}
	if b, _, _ := f.place(t, other); b == "" {
		t.Error("the other request is in no batch, want one")
	}
}

func TestQueueDeletesALegacyRowsPostgresRows(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	id := f.frozenRequest(t, f.projectID, profileID, "user-1", profileID)

	f.pass(t)

	if b, _, _ := f.place(t, id); b == "" {
		t.Error("the request is in no batch, want one")
	}
	if n := f.count(t, "profiles", "id", profileID); n != 0 {
		t.Errorf("%d profile rows left, want none", n)
	}
	if n := f.count(t, "profile_devices", "profile_id", profileID); n != 0 {
		t.Errorf("%d device rows left, want none", n)
	}
}

// A request in a batch has a statement number and at least one statement there, which Postgres
// holds it to: a pass reads a request with none as done on every table.
func TestBatchedRequestHasAStatement(t *testing.T) {
	f := newFixture(t)
	id := f.frozenRequest(t, f.projectID, "", "user-1")
	f.exec(t, "insert into erasure_batches (id) values ($1)", batchB1)
	for _, tt := range []struct {
		name                string
		batch, first, count any
		ok                  bool
	}{
		{"one statement", batchB1, 0, 1, true},
		{"in no batch", nil, nil, nil, true},
		{"no statement", batchB1, 0, 0, false},
		{"a negative number", batchB1, -1, 1, false},
		{"no number", batchB1, nil, 1, false},
		{"no count", batchB1, 0, nil, false},
	} {
		_, err := f.pg.PgW.Exec(t.Context(),
			"update compliance_requests set batch_id = $2, first_statement = $3, statement_count = $4 where id = $1",
			id, tt.batch, tt.first, tt.count)
		var pgErr *pgconn.PgError
		refused := errors.As(err, &pgErr) && pgErr.ConstraintName == "compliance_requests_batch_place_check"
		switch {
		case tt.ok && err != nil:
			t.Errorf("%s: %v, want it stored", tt.name, err)
		case !tt.ok && !refused:
			t.Errorf("%s: err %v, want compliance_requests_batch_place_check to refuse it", tt.name, err)
		}
	}
}

func TestStatementAtTheCapIsAccepted(t *testing.T) {
	t.Run("a full statement", func(t *testing.T) {
		f := newFixture(t)
		f.svc.newID = func() string { return batchB1 }
		fill := strings.Repeat(`'\`, 100)
		for i := range 200 {
			id := fmt.Sprintf("%03d", i) + fill[3:]
			f.frozenRequest(t, f.projectID, id, id)
		}

		f.pass(t)

		lim := f.svc.lim.bytes
		if l := f.longestRendering(t, batchB1, 0); l > lim || lim-l >= 1<<10 {
			t.Errorf("statement 0 renders %d bytes, want within 1 KiB of %d", l, lim)
		}
		f.wantAllQueued(t, batchB1, allTables...)
	})
	t.Run("the longest identifier", func(t *testing.T) {
		f := newFixture(t)
		f.svc.newID = func() string { return batchB1 }
		id := longestIdentifier(f.projectID, f.svc.lim)
		f.frozenRequest(t, f.projectID, id, id)

		f.pass(t)

		lim := f.svc.lim.bytes
		if l := f.longestRendering(t, batchB1, 0); l > lim || lim-l >= 8 {
			t.Errorf("statement 0 renders %d bytes, want within 8 of %d", l, lim)
		}
		f.wantAllQueued(t, batchB1, allTables...)
	})
}

// longestRendering is the length of statement n of batchID on the table that renders it longest,
// rebuilt from its requests.
func (f *fixture) longestRendering(t *testing.T, batchID string, n int) int {
	t.Helper()
	rows, err := f.svc.read.ListErasureStatementRequests(t.Context(), dbread.ListErasureStatementRequestsParams{
		BatchID: batchID, Statement: int32(n),
	})
	if err != nil {
		t.Fatalf("ListErasureStatementRequests: %v", err)
	}
	longest := 0
	for _, tb := range tables {
		var ps []pair
		for _, r := range rows {
			fr := frozen{id: r.ID, projectID: r.ProjectID, profileID: r.ProfileID.String, ids: r.DistinctIds}
			ps = append(ps, statementPairs(tb, fr, int(r.FirstStatement.Int32), int(r.StatementCount.Int32), n)...)
		}
		if len(ps) == 0 {
			continue
		}
		q, args := deleteStatement(tb, batchID, n, ps)
		longest = max(longest, renderedLen(q, args))
	}
	return longest
}

// longestIdentifier is the longest identifier of quotes and backslashes that a request in projectID
// can have alone in a statement under lim, as its profile id too.
func longestIdentifier(projectID string, lim limits) string {
	of := func(n int) string { return strings.Repeat(`'\`, n/2) + strings.Repeat("'", n%2) }
	fits := func(n int) bool {
		r := frozen{id: "r", projectID: projectID, profileID: of(n), ids: []string{of(n)}}
		return len(planBatch([]frozen{r}, lim).placed) == 1
	}
	lo, hi := 1, lim.bytes // fits(lo) and not fits(hi)
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; fits(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return of(lo)
}

// A request with no profile is done on profile_aliases from the start, so a statement there whose
// only profile went with its project waits on nobody.
func TestQueueSkipsAProfileStatementLeftWithNoProfile(t *testing.T) {
	f := newFixture(t)
	f.svc.newID = func() string { return batchB1 }
	p2 := f.project(t)
	f.frozenRequest(t, f.projectID, "", "user-1")
	f.frozenRequest(t, p2, "profile-2", "profile-2")
	f.form(t)
	f.exec(t, "delete from projects where id = $1", p2)

	f.queue(t)

	for _, tb := range tables {
		want := 1
		if tb.byProfile {
			want = 0
		}
		if c := f.commands(t, tb.name, marker(batchB1, 0)); c != want {
			t.Errorf("%s: %d commands hold statement 0's marker, want %d", tb.name, c, want)
		}
	}
	left, err := f.svc.read.ListUnqueuedErasureStatements(t.Context())
	if err != nil {
		t.Fatalf("ListUnqueuedErasureStatements: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("statements left to queue: %+v, want none", left)
	}
}

// A request another writer finishes after the pass lists it, as the old worker can during the
// cutover, stays out of the batch, and the batch gets no statement for it.
func TestFormLeavesARequestFinishedElsewhere(t *testing.T) {
	f := newFixture(t)
	id := f.frozenRequest(t, f.projectID, "", "user-1")
	r := frozen{id: id, projectID: f.projectID, ids: []string{"user-1"}}
	f.exec(t, "update compliance_requests set status = 'completed', completed_at = now() where id = $1", id)

	if _, err := f.svc.recordBatch(t.Context(), batchB1, planBatch([]frozen{r}, f.svc.lim), map[string]frozen{id: r}); err != nil {
		t.Fatalf("recordBatch: %v", err)
	}

	if b, _, _ := f.place(t, id); b != "" {
		t.Errorf("the completed request was placed in batch %q", b)
	}
	if r := f.row(t, id); r.status != "completed" {
		t.Errorf("status %q, want completed", r.status)
	}
	if sts := f.statements(t, batchB1); len(sts) != 0 {
		t.Errorf("statements %+v for a batch that placed no request", sts)
	}
}

// A request can leave processing between a pass listing its statement and reading the statement's
// requests, as one the old worker finishes during the cutover can. The statement, left with
// nothing to delete, is neither queued nor recorded queued, and takes none of its table's deletes.
func TestQueueStatementWithNoRequestLeft(t *testing.T) {
	f := newFixture(t)
	f.svc.newID = func() string { return batchB1 }
	id := f.frozenRequest(t, f.projectID, "", "user-1")
	f.form(t)
	f.exec(t, "update compliance_requests set status = 'completed', completed_at = now() where id = $1", id)

	sent, err := f.svc.queueStatement(t.Context(), f.mutations(t), batchB1, "events", 0)
	if err != nil {
		t.Fatalf("queueStatement: %v", err)
	}
	if sent {
		t.Error("queueStatement says it sent a delete, want none")
	}

	if c := f.commands(t, "events", marker(batchB1, 0)); c != 0 {
		t.Errorf("%d commands hold statement 0's marker, want none", c)
	}
	for _, s := range f.statements(t, batchB1) {
		if s.queued {
			t.Errorf("%s statement %d was recorded queued", s.table, s.n)
		}
	}
}
