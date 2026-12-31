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
	if got, want := f.countries(t, p), map[string]string{"gone": "IN", "recent": "IN"}; !maps.Equal(got, want) {
		t.Fatalf("countries before the run = %v, want %v", got, want)
	}

	pass(t, f.service(t, billing.Config{}, true), t0.Add(month))
	waitForMutations(t, f)
	if got, want := f.countries(t, p), map[string]string{"recent": "IN"}; !maps.Equal(got, want) {
		t.Errorf("countries after the run = %v, want %v", got, want)
	}
}

// countries reads the last known country of everybody the project's activity table has.
func (f *fixture) countries(t *testing.T, projectID string) map[string]string {
	t.Helper()
	rows, err := f.ch.Conn.Query(t.Context(), "SELECT distinct_id, argMaxMerge(last_place_state).1 FROM distinct_id_activity_states"+
		" WHERE project_id = ? GROUP BY distinct_id", projectID)
	if err != nil {
		t.Fatalf("read the countries: %v", err)
	}
	defer func() { _ = rows.Close() }()
	countries := map[string]string{}
	for rows.Next() {
		var id, country string
		if err := rows.Scan(&id, &country); err != nil {
			t.Fatalf("scan a country: %v", err)
		}
		countries[id] = country
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the countries: %v", err)
	}
	return countries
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
	// As the view left them before migration 022.
	f.exec(t, "ALTER TABLE distinct_id_activity_states UPDATE last_place_state = defaultValueOfArgumentType(last_place_state) WHERE 1 SETTINGS mutations_sync = 1")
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
	if got := f.countries(t, p)["recent"]; got != "IN" {
		t.Errorf("recent's country = %q after the backfill, want IN", got)
	}
}
