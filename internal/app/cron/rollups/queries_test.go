package rollups

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// seedRequest records a compliance request in a new project and returns the
// project's id and the request's. A zero completedAt leaves completed_at null.
func seedRequest(t *testing.T, pg *testutil.TestPostgres, kind, status string, eventsAffected int, completedAt time.Time) (projectID, id string) {
	t.Helper()
	ctx := t.Context()
	w := dbwrite.New(pg.PgW)
	orgID := xid.New().String()
	projectID, id = xid.New().String(), xid.New().String()
	if _, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Org"}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	if _, err := w.CreateProject(ctx, dbwrite.CreateProjectParams{ID: projectID, OrgID: orgID, DisplayName: "Web shop"}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	var completed any
	if !completedAt.IsZero() {
		completed = completedAt
	}
	if _, err := pg.PgW.Exec(ctx,
		"insert into compliance_requests (id, project_id, kind, external_id, status, events_affected, completed_at) values ($1, $2, $3, 'person@example.com', $4, $5, $6)",
		id, projectID, kind, status, eventsAffected, completed); err != nil {
		t.Fatalf("record the request: %v", err)
	}
	return projectID, id
}

// exec runs sql on the writer pool.
func exec(t *testing.T, pg *testutil.TestPostgres, sql string, args ...any) {
	t.Helper()
	if _, err := pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// pgNow reads Postgres's clock.
func pgNow(t *testing.T, pg *testutil.TestPostgres) time.Time {
	t.Helper()
	var now time.Time
	if err := pg.PgW.QueryRow(t.Context(), "select now()").Scan(&now); err != nil {
		t.Fatalf("read now(): %v", err)
	}
	return now
}

// cleared reports whether request id has its rollups_cleared_at set.
func cleared(t *testing.T, pg *testutil.TestPostgres, id string) bool {
	t.Helper()
	var set bool
	if err := pg.PgW.QueryRow(t.Context(),
		"select rollups_cleared_at is not null from compliance_requests where id = $1", id).Scan(&set); err != nil {
		t.Fatalf("read request %s: %v", id, err)
	}
	return set
}

// Only a completed erasure that no rebuild has cleared waits, and the listing
// carries the time Postgres read it at. One that found no events waits too: the
// count is read at the freeze, and an event that arrives before the delete is
// queued is deleted from events but stays in the rollups.
func TestListEraseRequestsAwaitingRollupsListsOnlyWaiting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	done := time.Now().Add(-time.Hour)
	_, waiting := seedRequest(t, pg, "erase", "completed", 3, done)
	_, noEvents := seedRequest(t, pg, "erase", "completed", 0, done.Add(time.Minute))
	seedRequest(t, pg, "export", "completed", 3, done)
	seedRequest(t, pg, "erase", "failed", 3, time.Time{})
	_, marked := seedRequest(t, pg, "erase", "completed", 3, done)
	exec(t, pg, "update compliance_requests set rollups_cleared_at = now() where id = $1", marked)

	before := pgNow(t, pg)
	rows, err := dbread.New(pg.PgW).ListEraseRequestsAwaitingRollups(t.Context())
	after := pgNow(t, pg)
	if err != nil {
		t.Fatalf("ListEraseRequestsAwaitingRollups: %v", err)
	}
	if len(rows) != 2 || rows[0].ID != waiting || rows[1].ID != noEvents {
		t.Fatalf("listed %+v, want %s, then %s, which found no events", rows, waiting, noEvents)
	}
	if at := rows[0].ListedAt.Time; at.Before(before) || at.After(after) {
		t.Errorf("listed at %s, want between %s and %s", at, before, after)
	}
}

// Marking sets only the ids it is given, and a marked request isn't marked again.
func TestMarkEraseRequestsRollupsClearedMarksOnlyTheIDsGiven(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	done := time.Now().Add(-time.Hour)
	_, a := seedRequest(t, pg, "erase", "completed", 3, done)
	_, b := seedRequest(t, pg, "erase", "completed", 3, done)
	w := dbwrite.New(pg.PgW)

	n, err := w.MarkEraseRequestsRollupsCleared(t.Context(), []string{a})
	if err != nil || n != 1 {
		t.Fatalf("marked %d, %v; want 1", n, err)
	}
	if !cleared(t, pg, a) {
		t.Error("the id given was not marked")
	}
	if cleared(t, pg, b) {
		t.Error("an id not given was marked")
	}
	if n, err = w.MarkEraseRequestsRollupsCleared(t.Context(), []string{a}); err != nil || n != 0 {
		t.Fatalf("marking again marked %d, %v; want 0", n, err)
	}
}

// Only a completed erasure can be marked: the column's check refuses any other.
func TestRollupsClearedCheckRefusesAnOpenRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	_, id := seedRequest(t, pg, "erase", "pending", 0, time.Time{})

	_, err := pg.PgW.Exec(t.Context(), "update compliance_requests set rollups_cleared_at = now() where id = $1", id)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("marking a pending request: %v, want a check violation (23514)", err)
	}
}
