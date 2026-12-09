package rollup30m_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// open returns a database/sql handle on the test's database, the kind goose hands
// migration 019.
func open(t *testing.T, ch *testutil.TestClickHouse) *sql.DB {
	t.Helper()
	db, err := sql.Open("clickhouse", ch.URL)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// insertAt inserts one event with an explicit insert_time, which ingestion never
// sets: it stands in for a row ClickHouse stamped on either side of a cutover.
func insertAt(ctx context.Context, t *testing.T, conn driver.Conn, project, distinctID string, occur, inserted time.Time) {
	t.Helper()
	if err := conn.Exec(ctx,
		`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, insert_time, country)
		 VALUES (?, ?, ?, 'page_view', ?, ?, ?, '')`,
		uuid.NewString(), project, distinctID, uuid.NewString(), occur, inserted); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

// insert inserts one event, stamped by ClickHouse as ingestion's are.
func insert(ctx context.Context, t *testing.T, conn driver.Conn, project, distinctID string, occur time.Time, auto map[string]string) {
	t.Helper()
	testutil.InsertEvent(ctx, t, conn, uuid.NewString(), project, distinctID, "page_view", uuid.NewString(), auto, nil, occur)
}

// totals reads the $__total__ count per bucket, and the distinct users over
// every bucket.
func totals(ctx context.Context, t *testing.T, conn driver.Conn, project string) (map[time.Time]uint64, uint64) {
	t.Helper()
	rows, err := conn.Query(ctx,
		`SELECT bucket, sum(cnt) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$__total__' GROUP BY bucket`, project)
	if err != nil {
		t.Fatalf("read rollup: %v", err)
	}
	defer func() { _ = rows.Close() }()
	got := map[time.Time]uint64{}
	for rows.Next() {
		var b time.Time
		var n uint64
		if err := rows.Scan(&b, &n); err != nil {
			t.Fatalf("scan rollup: %v", err)
		}
		got[b.UTC()] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rollup rows: %v", err)
	}
	var users uint64
	if err := conn.QueryRow(ctx,
		`SELECT uniqMerge(uniq_state) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$__total__'`, project).Scan(&users); err != nil {
		t.Fatalf("read users: %v", err)
	}
	return got, users
}

// checkTotals fails unless the rollup holds exactly want per bucket and users
// distinct users for project.
func checkTotals(ctx context.Context, t *testing.T, conn driver.Conn, project string, want map[time.Time]uint64, users uint64) {
	t.Helper()
	got, gotUsers := totals(ctx, t, conn, project)
	if len(got) != len(want) {
		t.Errorf("buckets %v, want %v", got, want)
	}
	for b, n := range want {
		if got[b] != n {
			t.Errorf("bucket %s = %d, want %d", b.Format(time.RFC3339), got[b], n)
		}
	}
	if gotUsers != users {
		t.Errorf("users = %d, want %d", gotUsers, users)
	}
}

// viewQuery returns the finished view's CREATE statement.
func viewQuery(ctx context.Context, t *testing.T, db *sql.DB) string {
	t.Helper()
	var q string
	if err := db.QueryRowContext(ctx,
		"SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", rollup30m.View).Scan(&q); err != nil {
		t.Fatalf("read %s: %v", rollup30m.View, err)
	}
	return q
}

func mustBuilt(ctx context.Context, t *testing.T, db *sql.DB, want bool) {
	t.Helper()
	built, err := rollup30m.Built(ctx, db)
	if err != nil {
		t.Fatalf("Built: %v", err)
	}
	if built != want {
		t.Fatalf("Built = %t, want %t", built, want)
	}
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The harness migrates every test database, and migration 019 built the rollup
// there over an empty events table: a view with no cutover, so every event a
// test inserts reaches the rollup.
func TestIntegration_MigrationBuildsRollup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)

	mustBuilt(ctx, t, db, true)
	if q := viewQuery(ctx, t, db); strings.Contains(q, "insert_time") {
		t.Errorf("an empty events table got a view with a cutover:\n%s", q)
	}
	insert(ctx, t, ch.Conn, "proj_migrated", "u1", at(t, "2026-12-09T10:40:00Z"), nil)
	checkTotals(ctx, t, ch.Conn, "proj_migrated", map[time.Time]uint64{at(t, "2026-12-09T10:30:00Z"): 1}, 1)
}

// TestIntegration_BuildCountsEachEventOnce builds over existing events on a
// server whose zone isn't UTC. Each event lands in the rollup exactly once,
// whichever side of the cutover its insert_time falls: rows inserted before the
// build, a row still in flight at the cutover, and a late event whose occur_time
// is old but whose insert_time is after the cutover.
func TestIntegration_BuildCountsEachEventOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_rebuild"

	// A database migrated to 018 only: the table, no view.
	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-10-03T10:10:00Z"), nil)
	insert(ctx, t, ch.Conn, project, "u2", at(t, "2026-11-20T23:50:00Z"), map[string]string{"$country": "DE"})

	const settle = time.Minute
	var cutover time.Time
	err := rollup30m.Build(ctx, db, rollup30m.Options{
		Settle: settle,
		Wait: func(_ context.Context, until time.Time) error {
			// The view exists, but the build hasn't finished.
			mustBuilt(ctx, t, db, false)
			cutover = until.Add(-settle)
			insertAt(ctx, t, ch.Conn, project, "u3", at(t, "2026-11-20T23:55:00Z"), cutover.Add(time.Minute))
			insertAt(ctx, t, ch.Conn, project, "u4", at(t, "2026-12-01T00:05:00Z"), cutover.Add(-time.Second))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if cutover.IsZero() {
		t.Fatal("the build never waited for its cutover")
	}
	mustBuilt(ctx, t, db, true)
	if q := viewQuery(ctx, t, db); !strings.Contains(q, "insert_time >=") {
		t.Errorf("the view has no cutover:\n%s", q)
	}

	want := map[time.Time]uint64{
		at(t, "2026-10-03T10:00:00Z"): 1,
		at(t, "2026-11-20T23:30:00Z"): 2,
		at(t, "2026-12-01T00:00:00Z"): 1,
	}
	check := func(label string) {
		t.Helper()
		t.Run(label, func(t *testing.T) {
			checkTotals(ctx, t, ch.Conn, project, want, 4)
			var de uint64
			if err := ch.Conn.QueryRow(ctx,
				`SELECT sum(cnt) FROM dashboard_event_rollup_30m
				 WHERE project_id = ? AND dim_name = '$country' AND dim_value = 'DE'`, project).Scan(&de); err != nil {
				t.Fatalf("read country: %v", err)
			}
			if de != 1 {
				t.Errorf("$country DE = %d, want 1", de)
			}
		})
	}
	check("first build")

	// Another build would empty a table servers may be reading: refused unless asked.
	if err := rollup30m.Build(ctx, db, rollup30m.Options{}); !errors.Is(err, rollup30m.ErrInUse) {
		t.Fatalf("build without Truncate: err = %v, want ErrInUse", err)
	}
	check("refused build")

	// The synthetic insert_times above sit ahead of the clock, so this build's
	// cutover is placed after them, as it would be on a real server.
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Truncate: true,
		Lead:     2 * time.Hour,
		Wait:     func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("build with Truncate: %v", err)
	}
	check("build with Truncate")
}

// TestIntegration_BuildWaitsForClickHouseClock runs a build with no stand-in
// for the wait: ClickHouse's clock sets the cutover and ends the wait, and the
// renamed view goes on counting new events.
func TestIntegration_BuildWaitsForClickHouseClock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_clock"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)

	const lead, settle = time.Second, time.Second
	start := time.Now()
	if err := rollup30m.Build(ctx, db, rollup30m.Options{Lead: lead, Settle: settle}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if took := time.Since(start); took < lead+settle-50*time.Millisecond {
		t.Errorf("the build took %s; it can't have waited %s past ClickHouse's clock", took, lead+settle)
	}
	mustBuilt(ctx, t, db, true)

	insert(ctx, t, ch.Conn, project, "u2", at(t, "2026-12-01T08:20:00Z"), nil)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 2}, 2)
}

// The backfill reads one UTC month at a time, its bounds compared as DateTime64.
// ClickHouse prunes parts by a whole-second bound on occur_time as if it were a
// second earlier, so with toDateTime bounds a part whose rows all sit in a
// month's last second would fall out of both months.
func TestIntegration_BackfillKeepsAMonthsLastSecond(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_month_end"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	// One insert each, so each event is a part of its own.
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-11-30T23:59:59.999Z"), nil)
	insert(ctx, t, ch.Conn, project, "u2", at(t, "2026-12-01T00:00:00Z"), nil)
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{
		at(t, "2026-11-30T23:30:00Z"): 1,
		at(t, "2026-12-01T00:00:00Z"): 1,
	}, 2)
}

// Over an empty events table there is nothing to backfill, so a build creates
// a view with no cutover and never waits.
func TestIntegration_BuildOnEmptyEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	mustBuilt(ctx, t, db, false)
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error {
			t.Error("a build over an empty events table waited for a cutover")
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	mustBuilt(ctx, t, db, true)
	if q := viewQuery(ctx, t, db); strings.Contains(q, "insert_time") {
		t.Errorf("an empty events table got a view with a cutover:\n%s", q)
	}
	insert(ctx, t, ch.Conn, "proj_empty", "u1", at(t, "2026-12-09T10:05:00Z"), nil)
	checkTotals(ctx, t, ch.Conn, "proj_empty", map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
}

// A build cut off part way leaves the rollup unbuilt, refuses a build that
// would not truncate, and is started over by one that does.
func TestIntegration_InterruptedBuildStartsOver(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_interrupted"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)
	cutOff := errors.New("cut off")
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error { return cutOff },
	}); !errors.Is(err, cutOff) {
		t.Fatalf("Build = %v, want the wait's error", err)
	}
	mustBuilt(ctx, t, db, false)

	// The table is still empty, but the unfinished view may belong to a build
	// that is still running.
	if err := rollup30m.Build(ctx, db, rollup30m.Options{}); !errors.Is(err, rollup30m.ErrInUse) {
		t.Fatalf("build without Truncate over an unfinished one: err = %v, want ErrInUse", err)
	}

	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Truncate: true,
		Wait:     func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("build with Truncate: %v", err)
	}
	mustBuilt(ctx, t, db, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 1}, 1)
}
