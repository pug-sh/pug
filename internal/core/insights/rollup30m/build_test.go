package rollup30m_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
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

// count runs a query that returns one count.
func count(ctx context.Context, t *testing.T, db *sql.DB, query string) uint64 {
	t.Helper()
	var n uint64
	if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// waitUntil polls cond until it holds, failing the test after ten seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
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

// forEachRollup runs test once per rollup, as a subtest named after its table.
func forEachRollup(t *testing.T, test func(t *testing.T, r *rollup30m.Rollup)) {
	t.Helper()
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		t.Run(r.Table(), func(t *testing.T) { test(t, r) })
	}
}

// countRows selects each rollup's rows that count every event: the event
// rollup's $__total__ dimension, and the numeric rollup's event rows.
var countRows = map[*rollup30m.Rollup]string{
	rollup30m.Events:  "dim_name = '$__total__'",
	rollup30m.Numeric: "property = '" + rollup30m.EventRowProperty + "'",
}

// checkCounts fails unless r's count rows hold exactly want per bucket for
// project.
func checkCounts(ctx context.Context, t *testing.T, conn driver.Conn, r *rollup30m.Rollup, project string, want map[time.Time]uint64) {
	t.Helper()
	rows, err := conn.Query(ctx,
		"SELECT bucket, sum(cnt) FROM "+r.Table()+" WHERE project_id = ? AND "+countRows[r]+" GROUP BY bucket", project)
	if err != nil {
		t.Fatalf("read %s: %v", r.Table(), err)
	}
	defer func() { _ = rows.Close() }()
	got := map[time.Time]uint64{}
	for rows.Next() {
		var b time.Time
		var n uint64
		if err := rows.Scan(&b, &n); err != nil {
			t.Fatalf("scan %s: %v", r.Table(), err)
		}
		got[b.UTC()] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s rows: %v", r.Table(), err)
	}
	if len(got) != len(want) {
		t.Errorf("%s buckets %v, want %v", r.Table(), got, want)
	}
	for b, n := range want {
		if got[b] != n {
			t.Errorf("%s bucket %s = %d, want %d", r.Table(), b.Format(time.RFC3339), got[b], n)
		}
	}
}

// checkUsers fails unless the event rollup counts users distinct users for
// project over every bucket. The numeric rollup keeps no users, so for it there
// is nothing to check.
func checkUsers(ctx context.Context, t *testing.T, conn driver.Conn, r *rollup30m.Rollup, project string, users uint64) {
	t.Helper()
	if r != rollup30m.Events {
		return
	}
	var got uint64
	if err := conn.QueryRow(ctx,
		`SELECT uniqMerge(uniq_state) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$__total__'`, project).Scan(&got); err != nil {
		t.Fatalf("read users: %v", err)
	}
	if got != users {
		t.Errorf("users = %d, want %d", got, users)
	}
}

// checkTotals fails unless the event rollup holds exactly want per bucket and
// users distinct users for project.
func checkTotals(ctx context.Context, t *testing.T, conn driver.Conn, project string, want map[time.Time]uint64, users uint64) {
	t.Helper()
	checkCounts(ctx, t, conn, rollup30m.Events, project, want)
	checkUsers(ctx, t, conn, rollup30m.Events, project, users)
}

// viewQuery returns r's finished view's CREATE statement.
func viewQuery(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) string {
	t.Helper()
	var q string
	if err := db.QueryRowContext(ctx,
		"SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", r.View()).Scan(&q); err != nil {
		t.Fatalf("read %s: %v", r.View(), err)
	}
	return q
}

func mustBuilt(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, want bool) {
	t.Helper()
	built, err := r.Built(ctx, db)
	if err != nil {
		t.Fatalf("Built: %v", err)
	}
	if built != want {
		t.Fatalf("%s: Built = %t, want %t", r.Table(), built, want)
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

// The harness migrates every test database, and migrations 019 and 022 built
// the rollups there over an empty events table: views with no cutover, so every
// event a test inserts reaches them.
func TestIntegration_MigrationBuildsRollup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)

		mustBuilt(ctx, t, db, r, true)
		if q := viewQuery(ctx, t, db, r); strings.Contains(q, "insert_time") {
			t.Errorf("an empty events table got a view with a cutover:\n%s", q)
		}
		insert(ctx, t, ch.Conn, "proj_migrated", "u1", at(t, "2026-12-09T10:40:00Z"), nil)
		checkCounts(ctx, t, ch.Conn, r, "proj_migrated", map[time.Time]uint64{at(t, "2026-12-09T10:30:00Z"): 1})
		checkUsers(ctx, t, ch.Conn, r, "proj_migrated", 1)
	})
}

// TestIntegration_TableColumnsMatchTheMigration pins each rollup's column list to
// the table its migration creates, names and types in order. A rebuild compares
// the live table's columns with the list, so a list that drifted from the
// migration would refuse every rebuild.
func TestIntegration_TableColumnsMatchTheMigration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)

	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		if got := tableColumns(ctx, t, db, r.Table()); !slices.Equal(got, r.TableColumns()) {
			t.Errorf("%s has columns %v, TableColumns is %v", r.Table(), got, r.TableColumns())
		}
	}
}

// tableColumns reads a table's columns, in order, as system.columns names and
// types them.
func tableColumns(ctx context.Context, t *testing.T, db *sql.DB, table string) []rollup30m.Column {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		"SELECT name, type FROM system.columns WHERE database = currentDatabase() AND table = ? ORDER BY position", table)
	if err != nil {
		t.Fatalf("read %s's columns: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	var cols []rollup30m.Column
	for rows.Next() {
		var c rollup30m.Column
		if err := rows.Scan(&c.Name, &c.Type); err != nil {
			t.Fatalf("scan %s's columns: %v", table, err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %s's columns: %v", table, err)
	}
	return cols
}

// TestIntegration_BuildCountsEachEventOnce builds over existing events on a
// server whose zone isn't UTC. Each event lands in the rollup exactly once,
// whichever side of the cutover its insert_time falls: rows inserted before the
// build, a row still in flight at the cutover, and a late event whose occur_time
// is old but whose insert_time is after the cutover. A build with Truncate then
// rebuilds the built rollup in place.
func TestIntegration_BuildCountsEachEventOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouseIST(t)
		ctx := context.Background()
		db := open(t, ch)
		const project = "proj_rebuild"

		// A database migrated up to the rollup's table only: the table, no view.
		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-10-03T10:10:00Z"), nil)
		insert(ctx, t, ch.Conn, project, "u2", at(t, "2026-11-20T23:50:00Z"), map[string]string{"$country": "DE"})

		const settle = time.Minute
		var cutover time.Time
		err := r.Build(ctx, db, rollup30m.Options{
			Settle: settle,
			Wait: func(_ context.Context, until time.Time) error {
				// The view exists, but the build hasn't finished.
				mustBuilt(ctx, t, db, r, false)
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
		mustBuilt(ctx, t, db, r, true)
		if q := viewQuery(ctx, t, db, r); !strings.Contains(q, "insert_time >=") {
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
				checkCounts(ctx, t, ch.Conn, r, project, want)
				checkUsers(ctx, t, ch.Conn, r, project, 4)
				if r != rollup30m.Events {
					return
				}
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
		if err := r.Build(ctx, db, rollup30m.Options{}); !errors.Is(err, rollup30m.ErrInUse) {
			t.Fatalf("build without Truncate: err = %v, want ErrInUse", err)
		}
		check("refused build")

		// The synthetic insert_times above sit ahead of the clock, so this build's
		// cutover is placed after them, as it would be on a real server.
		if err := r.Build(ctx, db, rollup30m.Options{
			Truncate: true,
			Lead:     2 * time.Hour,
			Wait:     func(context.Context, time.Time) error { return nil },
		}); err != nil {
			t.Fatalf("build with Truncate: %v", err)
		}
		check("build with Truncate")
	})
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

	if err := rollup30m.Events.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)

	const lead, settle = time.Second, time.Second
	start := time.Now()
	if err := rollup30m.Events.Build(ctx, db, rollup30m.Options{Lead: lead, Settle: settle}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if took := time.Since(start); took < lead+settle-50*time.Millisecond {
		t.Errorf("the build took %s; it can't have waited %s past ClickHouse's clock", took, lead+settle)
	}
	mustBuilt(ctx, t, db, rollup30m.Events, true)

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
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		const project = "proj_month_end"

		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		// One insert each, so each event is a part of its own.
		insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-11-30T23:59:59.999Z"), nil)
		insert(ctx, t, ch.Conn, project, "u2", at(t, "2026-12-01T00:00:00Z"), nil)
		if err := r.Build(ctx, db, rollup30m.Options{
			Wait: func(context.Context, time.Time) error { return nil },
		}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		checkCounts(ctx, t, ch.Conn, r, project, map[time.Time]uint64{
			at(t, "2026-11-30T23:30:00Z"): 1,
			at(t, "2026-12-01T00:00:00Z"): 1,
		})
		checkUsers(ctx, t, ch.Conn, r, project, 2)
	})
}

// rollupFlags are the rollups' --rollup values on pug clickhouse rebuild-rollup.
var rollupFlags = map[*rollup30m.Rollup]string{rollup30m.Events: "events", rollup30m.Numeric: "numeric"}

// A month that needs more memory than the cap fails the build, and the error
// names the flag that raises it, on the command that rebuilds that rollup: a
// pug migrate stopped at a build has no other way past that month.
func TestIntegration_BackfillOverTheMemoryCapNamesTheFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		insert(ctx, t, ch.Conn, "proj_memory", "u1", at(t, "2026-11-20T10:00:00Z"), nil)
		err := r.Build(ctx, db, rollup30m.Options{
			MaxMemoryUsage: 1,
			Wait:           func(context.Context, time.Time) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "--max-memory-usage") || !strings.Contains(err.Error(), "--rollup "+rollupFlags[r]) {
			t.Fatalf("Build under a 1-byte cap = %v, want an error naming --rollup %s and --max-memory-usage", err, rollupFlags[r])
		}
	})
}

// A month whose GROUP BY outgrows half the memory cap spills it to disk and
// finishes under the cap, which without the spill it would need more than: a
// pug migrate stopped at such a month would have no way past it but a rebuild
// under a higher cap. Each event of the month has a project of its own, so its
// rows are keys of their own in both rollups, and the build counts each event
// once. The event rollup's month also needs the merge on insert off, which
// copied each block the INSERT wrote.
func TestIntegration_BackfillSpillsAMonthPastHalfTheMemoryCap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	// Without the spill, the month needs about 1.9 GB in the event rollup and
	// 1.4 GB in the numeric, with the settings below.
	const (
		events     = 150_000
		properties = 30
		memoryCap  = 1 << 30
	)
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		// Drop the other views on events, so the seed doesn't fill their tables
		// too.
		var views []string
		if err := db.QueryRowContext(ctx, "SELECT groupArray(name) FROM system.tables WHERE database = currentDatabase() AND engine = 'MaterializedView'").Scan(&views); err != nil {
			t.Fatalf("list views: %v", err)
		}
		for _, v := range views {
			if _, err := db.ExecContext(ctx, "DROP VIEW "+v); err != nil {
				t.Fatalf("drop %s: %v", v, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, custom_properties)
			SELECT generateUUIDv4(), concat('proj_', toString(number)), 'u1', 'play', generateUUIDv4(),
			       toDateTime64('2026-11-01 00:00:00', 3, 'UTC') + toIntervalSecond(number % 2592000),
			       mapFromArrays(arrayMap(i -> concat('p', toString(i)), range(?)),
			                     arrayMap(i -> CAST(toInt64(number + i), 'Variant(String, Int64, Float64, Bool, DateTime64(3))'), range(?)))
			FROM numbers(?)`, properties, properties, events); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Count every allocation against the cap, and read with as many threads
		// on any machine.
		bctx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_untracked_memory": 0, "max_threads": 4}))
		if err := r.Build(bctx, db, rollup30m.Options{MaxMemoryUsage: memoryCap, Wait: noWait.Wait}); err != nil {
			t.Fatalf("Build under a %d-byte cap: %v", memoryCap, err)
		}
		if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
			t.Fatalf("flush logs: %v", err)
		}
		var spilled, peak uint64
		if err := db.QueryRowContext(ctx, "SELECT sum(ProfileEvents['ExternalAggregationWritePart']), max(memory_usage) FROM system.query_log"+
			" WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND startsWith(query, 'INSERT INTO "+r.Table()+" (')").Scan(&spilled, &peak); err != nil {
			t.Fatalf("read the month's INSERT: %v", err)
		}
		if spilled == 0 {
			t.Errorf("the month's INSERT spilled nothing to disk, peaking at %d bytes under a %d-byte cap", peak, memoryCap)
		}
		var projects, counted uint64
		if err := db.QueryRowContext(ctx, "SELECT uniqExact(project_id), sum(cnt) FROM "+r.Table()+" WHERE "+countRows[r]).Scan(&projects, &counted); err != nil {
			t.Fatalf("read %s: %v", r.Table(), err)
		}
		if projects != events || counted != events {
			t.Errorf("%s holds %d projects counting %d events, want %d of each", r.Table(), projects, counted, events)
		}
	})
}

// openWith returns a database/sql handle on the test's database whose DSN also
// sets key, such as read_timeout.
func openWith(t *testing.T, ch *testutil.TestClickHouse, key, value string) *sql.DB {
	t.Helper()
	return openURL(t, ch.URL, url.Values{key: {value}})
}

// openURL returns a database/sql handle on rawURL with params added to its
// query.
func openURL(t *testing.T, rawURL string, params url.Values) *sql.DB {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %s: %v", rawURL, err)
	}
	q := u.Query()
	maps.Copy(q, params)
	u.RawQuery = q.Encode()
	db, err := sql.Open("clickhouse", u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// slowInserts makes every insert into r's table take seconds longer, through
// views that each sleep once for each block they read, for at most 3 seconds,
// the most ClickHouse sleeps for a block. An insert runs its views one after
// another.
func slowInserts(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, seconds int) {
	t.Helper()
	for i := 0; seconds > 0; i++ {
		s := min(seconds, 3)
		seconds -= s
		for _, q := range []string{
			fmt.Sprintf("CREATE TABLE slow_sink_%d (x UInt8) ENGINE = Null", i),
			fmt.Sprintf("CREATE MATERIALIZED VIEW slow_mv_%d TO slow_sink_%d AS SELECT sleep(%d) AS x FROM %s", i, i, s, r.Table()),
		} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatalf("slow the inserts into %s: %v", r.Table(), err)
			}
		}
	}
}

// A month whose INSERT outlives the connection's read timeout runs once and
// finishes. clickhouse-go sets that timeout once for each statement and never
// renews it while ClickHouse works, so without a deadline of the month's own,
// such a month broke the connection on every build.
func TestIntegration_BackfillMonthOutlivesTheReadTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		occur := at(t, "2026-11-20T10:00:00Z")
		insert(ctx, t, ch.Conn, "proj_slow", "u1", occur, nil)
		slowInserts(ctx, t, db, r, 2)

		if err := r.Build(ctx, openWith(t, ch, "read_timeout", "1s"), noWait); err != nil {
			t.Fatalf("Build with a month that outlives the read timeout: %v", err)
		}
		checkCounts(ctx, t, ch.Conn, r, "proj_slow", map[time.Time]uint64{occur: 1})
		if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
			t.Fatalf("flush logs: %v", err)
		}
		if n := count(ctx, t, db, "SELECT count() FROM system.query_log WHERE type = 'QueryStart'"+
			" AND current_database = currentDatabase() AND startsWith(query, 'INSERT INTO "+r.Table()+" (')"); n != 1 {
			t.Errorf("the month's INSERT started %d times, want once", n)
		}
	})
}

// A month that runs past its deadline fails the build, and the error names the
// month, the deadline and the flag that raises it.
func TestIntegration_BackfillPastItsDeadlineNamesTheFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		insert(ctx, t, ch.Conn, "proj_slow", "u1", at(t, "2026-11-20T10:00:00Z"), nil)
		slowInserts(ctx, t, db, r, 3)

		err := r.Build(ctx, db, rollup30m.Options{MaxExecutionTime: 1500 * time.Millisecond, Wait: noWait.Wait})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Build = %v, want the month's deadline exceeded", err)
		}
		for _, want := range []string{"2026-11", "1.5s", "--max-execution-time", "--rollup " + rollupFlags[r]} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error doesn't name %s: %v", want, err)
			}
		}
	})
}

// Over an empty events table there is nothing to backfill, so a build creates
// a view with no cutover and never waits.
func TestIntegration_BuildOnEmptyEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)

		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		mustBuilt(ctx, t, db, r, false)
		if err := r.Build(ctx, db, rollup30m.Options{
			Wait: func(context.Context, time.Time) error {
				t.Error("a build over an empty events table waited for a cutover")
				return nil
			},
		}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		mustBuilt(ctx, t, db, r, true)
		if q := viewQuery(ctx, t, db, r); strings.Contains(q, "insert_time") {
			t.Errorf("an empty events table got a view with a cutover:\n%s", q)
		}
		insert(ctx, t, ch.Conn, "proj_empty", "u1", at(t, "2026-12-09T10:05:00Z"), nil)
		checkCounts(ctx, t, ch.Conn, r, "proj_empty", map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1})
		checkUsers(ctx, t, ch.Conn, r, "proj_empty", 1)
	})
}

// Over an empty events table an insert begun before the view existed never
// writes to it, and there is no backfill to count it. A build that finds an
// insert still running there builds with a cutover instead, whose backfill counts
// the insert's rows: ClickHouse stamped them when the insert began, before the
// cutover.
func TestIntegration_BuildOnEmptyEventsCountsAnInsertUnderWay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_under_way"

	if err := rollup30m.Events.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	// The insert begins before the build and is sent while the build waits.
	batch, err := ch.Conn.PrepareBatch(ctx, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time)")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	t.Cleanup(func() { _ = batch.Abort() })
	if err := batch.Append(uuid.New(), project, "u1", "page_view", uuid.New(), at(t, "2026-12-09T10:05:00Z")); err != nil {
		t.Fatalf("append: %v", err)
	}
	sent := false
	send := func() {
		t.Helper()
		if sent {
			return
		}
		sent = true
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	if err := rollup30m.Events.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error {
			send()
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	// A build that finished without waiting left the insert to land after it.
	send()
	mustBuilt(ctx, t, db, rollup30m.Events, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
}

// An async insert sent with wait_for_async_insert off stops running once queued,
// and its flush then runs as a query of its own, in the server's default
// database. A flush that picked its views before the build's view existed, and
// commits after the build looked for rows, must send the build to a cutover as
// well.
func TestIntegration_BuildOnEmptyEventsCountsAnAsyncFlushUnderWay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_flush_under_way"

	if err := rollup30m.Events.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	// A column whose default sleeps holds the flush between picking its views and
	// committing.
	if err := ch.Conn.Exec(ctx, "ALTER TABLE events ADD COLUMN slow UInt8 DEFAULT sleepEachRow(2)"); err != nil {
		t.Fatalf("add a slow column: %v", err)
	}
	async := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"async_insert": 1, "wait_for_async_insert": 0,
		"async_insert_use_adaptive_busy_timeout": 0, "async_insert_busy_timeout_ms": 50,
	}))
	batch, err := ch.Conn.PrepareBatch(async, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time)")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := batch.Append(uuid.New(), project, "u1", "page_view", uuid.New(), at(t, "2026-12-09T10:05:00Z")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitUntil(t, "the flush to begin", func() bool {
		return count(ctx, t, db, "SELECT count() FROM system.processes WHERE query_kind = 'AsyncInsertFlush'"+
			" AND position(query, currentDatabase()) > 0") > 0
	})
	committed := func() bool {
		return count(ctx, t, db, "SELECT count() FROM events WHERE project_id = '"+project+"'") == 1
	}
	if err := rollup30m.Events.Build(ctx, db, rollup30m.Options{
		// The settle: the flush commits before the backfill reads events.
		Wait: func(context.Context, time.Time) error {
			waitUntil(t, "the flush to commit", committed)
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	// A build that finished without waiting left the flush to commit after it.
	waitUntil(t, "the flush to commit", committed)
	mustBuilt(ctx, t, db, rollup30m.Events, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
}

// noProcessesGrant fails every read of system.processes, as ClickHouse does for
// a user without the grant.
var noProcessesGrant = clickhouse.Settings{
	"additional_table_filters": "{'system.processes': 'throwIf(1, \\'no grant\\') = 0'}",
}

// Reading system.processes takes a grant that nothing else in a build needs. A
// build that can't read it over an empty events table can't tell whether an
// insert is under way, and builds with a cutover instead of failing.
func TestIntegration_BuildOnEmptyEventsWithoutProcessesTakesACutover(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_no_processes"

	if err := rollup30m.Events.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	denied := clickhouse.Context(ctx, clickhouse.WithSettings(noProcessesGrant))
	waited := false
	if err := rollup30m.Events.Build(denied, db, rollup30m.Options{
		// Stamped before the cutover, the event is the backfill's to count.
		Wait: func(context.Context, time.Time) error {
			waited = true
			insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-09T10:05:00Z"), nil)
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !waited {
		t.Error("the build finished without a cutover")
	}
	mustBuilt(ctx, t, db, rollup30m.Events, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
}

// A build cut off part way leaves the rollup unbuilt, refuses a build that
// would not truncate, and is started over by one that does.
func TestIntegration_InterruptedBuildStartsOver(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		const project = "proj_interrupted"

		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)
		cutOff := errors.New("cut off")
		if err := r.Build(ctx, db, rollup30m.Options{
			Wait: func(context.Context, time.Time) error { return cutOff },
		}); !errors.Is(err, cutOff) {
			t.Fatalf("Build = %v, want the wait's error", err)
		}
		mustBuilt(ctx, t, db, r, false)

		// The table is still empty, but the unfinished view may belong to a build
		// that is still running.
		if err := r.Build(ctx, db, rollup30m.Options{}); !errors.Is(err, rollup30m.ErrInUse) {
			t.Fatalf("build without Truncate over an unfinished one: err = %v, want ErrInUse", err)
		}

		if err := r.Build(ctx, db, rollup30m.Options{
			Truncate: true,
			Wait:     func(context.Context, time.Time) error { return nil },
		}); err != nil {
			t.Fatalf("build with Truncate: %v", err)
		}
		mustBuilt(ctx, t, db, r, true)
		checkCounts(ctx, t, ch.Conn, r, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 1})
		checkUsers(ctx, t, ch.Conn, r, project, 1)
	})
}

// A build rests on how ClickHouse runs an insert: it stamps insert_time and picks
// the views the insert writes to in the same moment, when the insert starts or,
// for an async insert, when ClickHouse flushes its buffer. So an insert begun
// before a view existed is stamped before it and never writes to it, and an async
// insert flushed after the view existed is stamped after it and does. This pins
// both on the ClickHouse the tests run.
func TestIntegration_InsertsStampRowsWhenTheyPickTheirViews(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		settings clickhouse.Settings
		// flushed is whether the insert picks its views at a flush that comes
		// after the view exists.
		flushed bool
	}{
		{name: "insert"},
		{name: "async insert", settings: clickhouse.Settings{"async_insert": 1, "wait_for_async_insert": 1}, flushed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, q := range []string{
				"DROP VIEW IF EXISTS stamp_mv SYNC",
				"DROP TABLE IF EXISTS stamp_src SYNC",
				"DROP TABLE IF EXISTS stamp_dst SYNC",
				"CREATE TABLE stamp_src (x UInt8, insert_time DateTime64(3) DEFAULT now64(3)) ENGINE = MergeTree ORDER BY x",
				"CREATE TABLE stamp_dst (x UInt8) ENGINE = MergeTree ORDER BY x",
			} {
				if err := ch.Conn.Exec(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			insertCtx := ctx
			if tc.settings != nil {
				insertCtx = clickhouse.Context(ctx, clickhouse.WithSettings(tc.settings))
			}
			batch, err := ch.Conn.PrepareBatch(insertCtx, "INSERT INTO stamp_src (x)")
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			// The pauses keep the insert's start, the view's creation and the
			// insert's send apart at insert_time's milliseconds.
			time.Sleep(20 * time.Millisecond)
			if err := ch.Conn.Exec(ctx, "CREATE MATERIALIZED VIEW stamp_mv TO stamp_dst AS SELECT x FROM stamp_src"); err != nil {
				t.Fatalf("create view: %v", err)
			}
			var created time.Time
			if err := ch.Conn.QueryRow(ctx, "SELECT now64(3)").Scan(&created); err != nil {
				t.Fatalf("read the clock: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
			if err := batch.Append(uint8(1)); err != nil {
				t.Fatalf("append: %v", err)
			}
			if err := batch.Send(); err != nil {
				t.Fatalf("send: %v", err)
			}

			var stamped time.Time
			if err := ch.Conn.QueryRow(ctx, "SELECT insert_time FROM stamp_src").Scan(&stamped); err != nil {
				t.Fatalf("read the row: %v", err)
			}
			var viewed uint64
			if err := ch.Conn.QueryRow(ctx, "SELECT count() FROM stamp_dst").Scan(&viewed); err != nil {
				t.Fatalf("read the view's table: %v", err)
			}
			switch {
			case tc.flushed && (!stamped.After(created) || viewed != 1):
				t.Errorf("stamped %s with the view there by %s, %d rows through the view; want a stamp after the view and 1 row",
					stamped.UTC().Format(time.RFC3339Nano), created.UTC().Format(time.RFC3339Nano), viewed)
			case !tc.flushed && (!stamped.Before(created) || viewed != 0):
				t.Errorf("stamped %s with the view there by %s, %d rows through the view; want a stamp before the view and no row",
					stamped.UTC().Format(time.RFC3339Nano), created.UTC().Format(time.RFC3339Nano), viewed)
			}
		})
	}
}

// A view that came to exist only after its cutover misses the rows stamped
// between the two: their inserts began before the view did, and the backfill
// stops at the cutover. So a build tries a new cutover, and gives up when every
// view comes too late, as with a lead in the past, leaving the rollup unbuilt
// for the next build to start over.
func TestIntegration_BuildRefusesAViewCreatedAfterItsCutover(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		const project = "proj_late_view"

		if err := r.Drop(ctx, db); err != nil {
			t.Fatalf("Drop: %v", err)
		}
		insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)
		if err := r.Build(ctx, db, rollup30m.Options{
			Lead: -time.Minute,
			Wait: func(context.Context, time.Time) error {
				t.Error("a build went on with a view created after its cutover")
				return nil
			},
		}); !errors.Is(err, rollup30m.ErrCutoverPassed) {
			t.Fatalf("Build = %v, want ErrCutoverPassed", err)
		}
		mustBuilt(ctx, t, db, r, false)

		if err := r.Build(ctx, db, rollup30m.Options{
			Truncate: true,
			Wait:     func(context.Context, time.Time) error { return nil },
		}); err != nil {
			t.Fatalf("build with Truncate: %v", err)
		}
		mustBuilt(ctx, t, db, r, true)
		checkCounts(ctx, t, ch.Conn, r, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 1})
		checkUsers(ctx, t, ch.Conn, r, project, 1)
	})
}
