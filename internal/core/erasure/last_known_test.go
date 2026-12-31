package erasure

import (
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
	"github.com/pug-sh/pug/internal/testutil"
)

const statesTable = "distinct_id_activity_states"

// visit inserts an event that says where distinctID is.
func (f *fixture) visit(t *testing.T, distinctID string) {
	t.Helper()
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, testutil.Event{
		EventID: uuid.NewString(), ProjectID: f.projectID, DistinctID: distinctID, Kind: "page_view", SessionID: uuid.NewString(),
		Auto: map[string]string{"$country": "IN", "$city": "Kochi"}, OccurTime: time.Now().Add(-time.Hour),
	})
}

// backfill runs what migration 023 runs.
func (f *fixture) backfill(t *testing.T) {
	t.Helper()
	db, err := sql.Open("clickhouse", f.ch.URL)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := lastknown.Backfill(t.Context(), db); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
}

// TestBackfillReadsNobodyBeingErased runs migration 023's backfill while an
// erasure's deletes wait their turn, so the person's events are still on disk. It
// writes no row for them.
func TestBackfillReadsNobodyBeingErased(t *testing.T) {
	f := newFixture(t)
	pid := f.profile(t, "erased")
	f.visit(t, "erased")
	f.visit(t, "stays")
	f.stopMerges(t, "events")
	f.stopMerges(t, statesTable)
	f.request(t, text(pid), text("erased"))
	f.pass(t)
	if n := f.unfinished(t, "events"); n != 1 {
		t.Fatalf("%d deletes wait on events, want the erasure's", n)
	}

	states := named(t, statesTable)
	f.backfill(t)
	if n := f.chRows(t, states, f.projectID, "erased"); n != 1 {
		t.Errorf("the erased person has %d activity rows, want the 1 from before the backfill", n)
	}
	if n := f.chRows(t, states, f.projectID, "stays"); n != 2 {
		t.Errorf("the other person has %d activity rows, want 2: the view's and the backfill's", n)
	}
}

// TestBackfillRepeatsErasuresDeletes puts a row where one lands that the backfill
// read before an erasure and wrote after it. A delete leaves the rows that come
// after it, so the backfill sends it again, word for word, and the request waits
// for that one too. No other job's delete is sent again.
func TestBackfillRepeatsErasuresDeletes(t *testing.T) {
	f := newFixture(t)
	const odd = "it's \\ \"odd\" {a:String} ? \n \u00fc"
	pid := f.profile(t, odd)
	f.visit(t, odd)
	f.stopMerges(t, "events") // holds the request open
	id := f.request(t, text(pid), text(odd))
	f.pass(t)
	f.waitForDeletesOn(t, statesTable)
	states := named(t, statesTable)
	if n := f.chRows(t, states, f.projectID, odd); n != 0 {
		t.Fatalf("%d activity rows after the erasure's delete, want none", n)
	}
	if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE "+statesTable+" DELETE WHERE project_id = 'purged' SETTINGS mutations_sync = 1"); err != nil {
		t.Fatalf("another job's delete: %v", err)
	}

	if err := f.ch.Conn.Exec(t.Context(), "INSERT INTO "+statesTable+" (project_id, distinct_id, bot, last_place_state)"+
		" SELECT ?, ?, 0, argMaxState(('IN', '', 'Kochi'), now64(3))", f.projectID, odd); err != nil {
		t.Fatalf("insert the late row: %v", err)
	}
	f.stopMerges(t, statesTable)
	f.backfill(t)
	batchID := f.outcome(t, id).batchID
	if n := f.commands(t, statesTable, "erasure:"+batchID+":"); n != 2 {
		t.Fatalf("%d of the erasure's deletes on %s, want its own and the repeated one", n, statesTable)
	}
	if n := f.commands(t, statesTable, "purged"); n != 1 {
		t.Errorf("%d of another job's deletes, want its 1", n)
	}

	f.startMerges(t, "events")
	f.waitForDeletesOn(t, "events")
	f.passAt(t, time.Now().Add(6*time.Minute))
	if o := f.outcome(t, id); o.completed {
		t.Error("the request is completed while the late row is there")
	}
	f.startMerges(t, statesTable)
	f.waitForDeletes(t)
	f.passAt(t, time.Now().Add(12*time.Minute))
	f.wantCompleted(t, id)
	if n := f.chRows(t, states, f.projectID, odd); n != 0 {
		t.Errorf("%d activity rows are left of the erased person", n)
	}
}
