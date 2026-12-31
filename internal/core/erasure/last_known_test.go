package erasure

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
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

// forgetPlaces leaves the activity table as it was before migration 022, whose rows say
// nothing of a last known place.
func (f *fixture) forgetPlaces(t *testing.T) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE "+statesTable+
		" UPDATE last_place_state = defaultValueOfArgumentType(last_place_state) WHERE 1 SETTINGS mutations_sync = 1"); err != nil {
		t.Fatalf("forget the places: %v", err)
	}
}

// known is what the activity table says of somebody: how many events, and from where.
type known struct {
	events uint64
	place  string
}

// known reads everybody in the project from the activity table.
func (f *fixture) known(t *testing.T) map[string]known {
	t.Helper()
	rows, err := f.ch.Conn.Query(t.Context(), "SELECT distinct_id, countMerge(total_events_state), argMaxMerge(last_place_state).3 FROM "+
		statesTable+" WHERE project_id = ? GROUP BY distinct_id", f.projectID)
	if err != nil {
		t.Fatalf("read the activity table: %v", err)
	}
	defer func() { _ = rows.Close() }()
	people := map[string]known{}
	for rows.Next() {
		var id string
		var k known
		if err := rows.Scan(&id, &k.events, &k.place); err != nil {
			t.Fatalf("scan a person: %v", err)
		}
		people[id] = k
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the activity table: %v", err)
	}
	return people
}

// late puts a row for each person where one lands that the backfill read before their
// erasure and wrote after it.
func (f *fixture) late(t *testing.T, distinctIDs ...string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(), "INSERT INTO "+statesTable+" (project_id, distinct_id, bot, last_place_state)"+
		" SELECT ?, id, 0, argMaxState(('IN', '', 'Kochi'), now64(3)) FROM (SELECT arrayJoin(?) AS id) GROUP BY id", f.projectID, distinctIDs); err != nil {
		t.Fatalf("insert the late rows: %v", err)
	}
}

// TestBackfillReadsNobodyBeingErased runs migration 023's backfill while an
// erasure's deletes wait their turn, so the person's events are still on disk. It
// writes nothing for them.
func TestBackfillReadsNobodyBeingErased(t *testing.T) {
	f := newFixture(t)
	pid := f.profile(t, "erased")
	f.visit(t, "erased")
	f.visit(t, "stays")
	f.forgetPlaces(t)
	f.stopMerges(t, "events")
	f.stopMerges(t, statesTable)
	f.request(t, text(pid), text("erased"))
	f.pass(t)
	if n := f.unfinished(t, "events"); n != 1 {
		t.Fatalf("%d deletes wait on events, want the erasure's", n)
	}

	f.backfill(t)
	want := map[string]known{"erased": {events: 1}, "stays": {events: 1, place: "Kochi"}}
	if got := f.known(t); !maps.Equal(got, want) {
		t.Errorf("the activity table says %v, want %v", got, want)
	}
}

// TestBackfillTakesBackWhatAnErasureMissed puts a late row beside two people whose
// erasure is under way, one of whom has come back since. Both lose what the backfill
// wrote, and nobody loses more: the one who came back keeps what they did since. The
// request waits for that as it does for its own delete. No other job's delete makes
// the backfill take anything back.
func TestBackfillTakesBackWhatAnErasureMissed(t *testing.T) {
	f := newFixture(t)
	const odd = "it's \\ \"odd\" {a:String} ? \n \u00fc"
	pid := f.profile(t, odd)
	f.alias(t, pid, "came-back")
	f.visit(t, odd)
	f.visit(t, "came-back")
	f.stopMerges(t, "events") // holds the request open
	id := f.request(t, text(pid), text(odd))
	f.pass(t)
	f.waitForDeletesOn(t, statesTable)
	if got := f.known(t); len(got) != 0 {
		t.Fatalf("after the erasure's delete the activity table says %v, want nothing", got)
	}
	if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE "+statesTable+" DELETE WHERE project_id = 'purged' SETTINGS mutations_sync = 1"); err != nil {
		t.Fatalf("another job's delete: %v", err)
	}

	f.events(t, "came-back", 2)
	f.late(t, odd)
	f.late(t, "came-back")
	f.stopMerges(t, statesTable)
	f.backfill(t)
	batchID := f.outcome(t, id).batchID
	if n := f.commands(t, statesTable, "erasure:"+batchID+":"); n != 3 {
		t.Errorf("%d commands on %s with the erasure's marker, want its own and the backfill's 2", n, statesTable)
	}
	if n := f.commands(t, statesTable, "purged"); n != 1 {
		t.Errorf("%d commands for another job's delete, want its 1", n)
	}

	f.startMerges(t, "events")
	f.waitForDeletesOn(t, "events")
	f.passAt(t, time.Now().Add(6*time.Minute))
	if o := f.outcome(t, id); o.completed {
		t.Error("the request is completed while the late rows are there")
	}
	f.startMerges(t, statesTable)
	f.waitForDeletes(t)
	f.passAt(t, time.Now().Add(12*time.Minute))
	f.wantCompleted(t, id)
	if got, want := f.known(t), map[string]known{"came-back": {events: 2}}; !maps.Equal(got, want) {
		t.Errorf("the activity table says %v, want %v", got, want)
	}
}

// TestBackfillTakesBackWhatNoRequestWaitsFor has a pass see the delete on the activity
// table done before the backfill writes its late row. The request is still open then,
// for events, and completes beside that row, since no pass looks at this table again.
// The row goes all the same, once ClickHouse gets to it.
func TestBackfillTakesBackWhatNoRequestWaitsFor(t *testing.T) {
	f := newFixture(t)
	pid := f.profile(t, "erased")
	f.visit(t, "erased")
	f.stopMerges(t, "events")
	id := f.request(t, text(pid), text("erased"))
	f.pass(t)
	f.waitForDeletesOn(t, statesTable)
	f.passAt(t, time.Now().Add(6*time.Minute))
	if o := f.outcome(t, id); o.completed || !slices.Contains(o.doneTables, statesTable) {
		t.Fatalf("completed is %t and the request is done with %v, want an open one that is done with %s", o.completed, o.doneTables, statesTable)
	}

	f.late(t, "erased")
	f.stopMerges(t, statesTable)
	f.backfill(t)
	f.startMerges(t, "events")
	f.waitForDeletesOn(t, "events")
	f.passAt(t, time.Now().Add(12*time.Minute))
	f.wantCompleted(t, id)
	if got, want := f.known(t), map[string]known{"erased": {place: "Kochi"}}; !maps.Equal(got, want) {
		t.Errorf("beside the completed request the activity table says %v, want %v", got, want)
	}
	f.startMerges(t, statesTable)
	f.waitForDeletes(t)
	if got := f.known(t); len(got) != 0 {
		t.Errorf("the activity table says %v, want nothing", got)
	}
}

// TestBackfillTakesBackAFullDelete runs after a delete of as many people as erasure
// puts into one, by identifiers that ClickHouse writes almost twice as long as they
// are. What takes their rows back is longer than a statement may be unless a query
// says so.
func TestBackfillTakesBackAFullDelete(t *testing.T) {
	f := newFixture(t)
	erased := make([]string, f.svc.lim.tuples)
	for i := range erased {
		erased[i] = fmt.Sprintf("%03d%s", i, strings.Repeat("\n", 44))
	}
	f.frozenRequest(t, f.projectID, "", erased...)
	f.pass(t)
	f.waitForDeletesOn(t, statesTable)
	var deletes, listed uint64
	if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count(), max(length(command)) FROM system.mutations WHERE database = currentDatabase() AND table = ?",
		statesTable).Scan(&deletes, &listed); err != nil {
		t.Fatalf("measure the delete: %v", err)
	}
	if deletes != 1 || listed < 200<<10 {
		t.Fatalf("%d deletes of up to %d bytes, want a single long one", deletes, listed)
	}

	f.late(t, erased...)
	if got := f.known(t); len(got) != len(erased) {
		t.Fatalf("the activity table has %d people, want the %d late rows", len(got), len(erased))
	}
	f.backfill(t)
	f.waitForDeletesOn(t, statesTable)
	if got := f.known(t); len(got) != 0 {
		t.Errorf("the activity table has %d people, want nobody", len(got))
	}
}
