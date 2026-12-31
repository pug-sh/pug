package retention_test

import (
	"context"
	"database/sql"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
	"github.com/pug-sh/pug/internal/testutil"
)

// Migration 023's backfill writes rows with a place and a client and no more. When a
// run deletes somebody's activity while the backfill reads their events, its row
// lands after the delete and is all there is of them. The next run takes it, since
// nothing in it says they were seen after the cut.
func TestPassDeletesABackfilledRowOnItsOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	f := newFixture(t)
	org := f.org(t, 90)
	f.seedState(t, org, 90)
	p := f.project(t, org)
	f.visit(t, p, "gone", old)
	f.visit(t, p, "recent", recent)
	f.exec(t, "ALTER TABLE distinct_id_activity_states DELETE WHERE distinct_id = 'gone' SETTINGS mutations_sync = 1")
	// The backfill skips whoever has no row, so an empty one stands for the deleted.
	f.exec(t, "INSERT INTO distinct_id_activity_states (project_id, distinct_id, bot) VALUES (?, 'gone', 0)", p)
	f.backfill(t)
	const rows = "SELECT distinct_id, count() FROM distinct_id_activity_states WHERE project_id = ? GROUP BY distinct_id"
	if got := f.keyCounts(t, rows, p); !maps.Equal(got, map[string]uint64{"gone": 2, "recent": 2}) {
		t.Fatalf("activity rows before the run = %v, want the backfill's beside each person's own", got)
	}

	pass(t, f.service(t, billing.Config{}, true), t0.Add(month))
	waitForMutations(t, f)
	if got := f.keyCounts(t, rows, p); !maps.Equal(got, map[string]uint64{"recent": 2}) {
		t.Errorf("activity rows after the run = %v, want only recent's 2", got)
	}
}

// visit inserts an event that says where distinctID is.
func (f *fixture) visit(t *testing.T, projectID, distinctID string, at time.Time) {
	t.Helper()
	testutil.InsertEvent(t.Context(), t, f.ch.Conn, uuid.NewString(), projectID, distinctID, "page_view", uuid.NewString(),
		map[string]string{"$country": "IN"}, nil, at)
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

// A run's delete of activity rows holds a query, which ClickHouse can't apply to
// rows as it reads them. One that waits must not fail the backfill.
func TestBackfillRunsBesideAWaitingDelete(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	f := newFixture(t)
	org := f.org(t, 90)
	f.seedState(t, org, 90)
	p := f.project(t, org)
	f.visit(t, p, "recent", recent)
	f.visit(t, p, "gone", old)
	f.exec(t, "SYSTEM STOP MERGES distinct_id_activity_states")
	t.Cleanup(func() {
		_ = f.ch.Conn.Exec(context.Background(), "SYSTEM START MERGES distinct_id_activity_states")
	})
	pass(t, f.service(t, billing.Config{}, true), t0.Add(month))
	if n := f.count(t, "SELECT count() FROM system.mutations WHERE database = currentDatabase()"+
		" AND table = 'distinct_id_activity_states' AND is_done = 0 AND position(command, 'maxMerge') > 0"); n != 1 {
		t.Fatalf("%d of the run's deletes wait on the activity table, want 1", n)
	}

	f.backfill(t)
	if n := f.count(t, "SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = 'recent'", p); n != 2 {
		t.Errorf("recent has %d activity rows, want 2: the view's and the backfill's", n)
	}
}
