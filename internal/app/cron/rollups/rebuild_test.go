package rollups

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// A pass over a waiting request rebuilds both 30-minute rollups from events, so
// neither holds anything of the erased person any more: not their exact amount,
// not their page's path, not their hashed id. Another person's values stay.
func TestIntegration_PassClearsAnErasedPersonFromBothRollups(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	db, err := chdb.OpenDB(&chdb.Config{URL: ch.URL})
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// The request comes first for its project's id; the pass lists it only after
	// the person's events are deleted.
	projectID, id := seedRequest(t, pg, "erase", "completed", 1, time.Now().Add(-time.Minute))
	at := time.Date(2026, 11, 10, 10, 5, 0, 0, time.UTC)
	testutil.InsertEvents(ctx, t, ch.Conn,
		testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "erased-1", Kind: "purchase", SessionID: uuid.NewString(),
			Auto: map[string]string{"$pathname": "/users/jane-doe"}, Custom: map[string]string{"amount": "9999"}, OccurTime: at,
		},
		testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "kept-1", Kind: "purchase", SessionID: uuid.NewString(),
			Auto: map[string]string{"$pathname": "/pricing"}, Custom: map[string]string{"amount": "10"}, OccurTime: at,
		})

	if got := maxAmount(ctx, t, db, projectID); got != 9999 {
		t.Fatalf("max amount %v before the pass, want 9999", got)
	}
	if !hasPath(ctx, t, db, projectID, "/users/jane-doe") {
		t.Fatal("no /users/jane-doe row before the pass")
	}
	if got := visitors(ctx, t, db, projectID, ""); got != 2 {
		t.Fatalf("%d visitors before the pass, want 2", got)
	}
	if got := visitors(ctx, t, db, projectID, "erased-1"); got != 2 {
		t.Fatalf("%d visitors with erased-1 merged in before the pass, want 2: its hash is in", got)
	}

	if _, err := db.ExecContext(ctx,
		"ALTER TABLE events DELETE WHERE project_id = ? AND distinct_id = 'erased-1' SETTINGS mutations_sync = 2", projectID); err != nil {
		t.Fatalf("delete the person's events: %v", err)
	}
	// Run's own pass, with only the settle's wait taken out.
	p := newPass(pg.PgW, db, config{Interval: 720 * time.Hour})
	p.opts.Wait = func(context.Context, time.Time) error { return nil }
	if err := p.run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	if got := maxAmount(ctx, t, db, projectID); got != 10 {
		t.Errorf("max amount %v after the pass, want 10", got)
	}
	if hasPath(ctx, t, db, projectID, "/users/jane-doe") {
		t.Error("a /users/jane-doe row is left after the pass")
	}
	if !hasPath(ctx, t, db, projectID, "/pricing") {
		t.Error("the kept person's /pricing row is gone after the pass")
	}
	if got := visitors(ctx, t, db, projectID, ""); got != 1 {
		t.Errorf("%d visitors after the pass, want 1", got)
	}
	if got := visitors(ctx, t, db, projectID, "erased-1"); got != 2 {
		t.Errorf("%d visitors with erased-1 merged in after the pass, want 2: its hash is gone", got)
	}
	if !cleared(t, pg, id) {
		t.Error("the request was not marked")
	}
	if _, ok := stamp(t, pg); !ok {
		t.Error("no stamp")
	}
}

// A run drops the copies a rebuild left, though no request waits.
func TestIntegration_PassDropsTheCopiesARebuildLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	db, err := chdb.OpenDB(&chdb.Config{URL: ch.URL})
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rollups := []*rollup30m.Rollup{rollup30m.Numeric, rollup30m.Events}
	for _, r := range rollups {
		if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.CopyTable()+" AS "+r.Table()); err != nil {
			t.Fatalf("leave a copy: %v", err)
		}
	}

	if err := newPass(pg.PgW, db, config{Interval: 720 * time.Hour}).run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, r := range rollups {
		var n uint64
		if err := db.QueryRowContext(ctx,
			"SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = ?", r.CopyTable()).Scan(&n); err != nil {
			t.Fatalf("look up %s: %v", r.CopyTable(), err)
		}
		if n != 0 {
			t.Errorf("%s remains", r.CopyTable())
		}
	}
}

// maxAmount reads the numeric rollup's maximum amount on the project's purchases.
func maxAmount(ctx context.Context, t *testing.T, db *sql.DB, projectID string) float64 {
	t.Helper()
	var m float64
	if err := db.QueryRowContext(ctx,
		"SELECT max(value_max) FROM "+rollup30m.NumericTable+" WHERE project_id = ? AND kind = 'purchase' AND property = 'amount'",
		projectID).Scan(&m); err != nil {
		t.Fatalf("read the maximum amount: %v", err)
	}
	return m
}

// hasPath reports whether the event rollup holds a $pathname row of path.
func hasPath(ctx context.Context, t *testing.T, db *sql.DB, projectID, path string) bool {
	t.Helper()
	var n uint64
	if err := db.QueryRowContext(ctx,
		"SELECT count() FROM "+rollup30m.Table+" WHERE project_id = ? AND dim_name = '$pathname' AND dim_value = ?",
		projectID, path).Scan(&n); err != nil {
		t.Fatalf("read the %s rows: %v", path, err)
	}
	return n > 0
}

// visitors merges the event rollup's visitor states for the project, with a
// state of distinctID merged in when it isn't empty. Merging in an id whose hash
// a state already holds leaves the count as it is.
func visitors(ctx context.Context, t *testing.T, db *sql.DB, projectID, distinctID string) uint64 {
	t.Helper()
	query := "SELECT uniqMerge(uniq_state) FROM " + rollup30m.Table + " WHERE project_id = ? AND dim_name = '$__total__'"
	args := []any{projectID}
	if distinctID != "" {
		query = "SELECT uniqMerge(s) FROM (SELECT uniq_state AS s FROM " + rollup30m.Table +
			" WHERE project_id = ? AND dim_name = '$__total__' UNION ALL SELECT uniqState(toString(?)))"
		args = append(args, distinctID)
	}
	var n uint64
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("merge the visitor states: %v", err)
	}
	return n
}
