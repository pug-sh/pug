package rollup30m_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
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

// checkCountries fails unless the rollup counts exactly want per country for project.
func checkCountries(ctx context.Context, t *testing.T, conn driver.Conn, project string, want map[string]uint64) {
	t.Helper()
	rows, err := conn.Query(ctx,
		`SELECT dim_value, sum(cnt) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$country' GROUP BY dim_value`, project)
	if err != nil {
		t.Fatalf("read countries: %v", err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]uint64{}
	for rows.Next() {
		var country string
		var n uint64
		if err := rows.Scan(&country, &n); err != nil {
			t.Fatalf("scan country: %v", err)
		}
		got[country] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("country rows: %v", err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("countries = %v, want %v", got, want)
	}
}

// keepCopies stops ClickHouse from merging events, so that an event sent twice keeps both its rows.
func keepCopies(ctx context.Context, t *testing.T, conn driver.Conn) {
	t.Helper()
	if err := conn.Exec(ctx, "SYSTEM STOP MERGES events"); err != nil {
		t.Fatalf("stop merges: %v", err)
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

// A client that gets no answer sends its events again, and events holds both copies until ClickHouse
// merges them. A build before that merge counts each event once, as its newest copy has it.
func TestIntegration_BuildCountsAnEventSentTwiceOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_sent_twice"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	keepCopies(ctx, t, ch.Conn)
	events := make([]testutil.Event, 5)
	for i := range events {
		events[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: fmt.Sprintf("u%d", i), Kind: "purchase", SessionID: uuid.NewString(),
			Auto: map[string]string{"$country": "DE"}, OccurTime: at(t, "2026-12-09T10:05:00Z").Add(time.Duration(i) * time.Second),
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	// They come again in reverse order, one of them from another country by then.
	slices.Reverse(events)
	events[0].Auto = map[string]string{"$country": "FR"}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	if n := count(ctx, t, db, "SELECT count() FROM events WHERE project_id = '"+project+"'"); n != 10 {
		t.Fatalf("events holds %d rows, want both copies of 5 events", n)
	}

	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 5}, 5)
	checkCountries(ctx, t, ch.Conn, project, map[string]uint64{"DE": 4, "FR": 1})
}

// An event can have a copy on each side of the cutover. The view counts the one stamped from the
// cutover on, so the backfill leaves out the one stamped before it.
func TestIntegration_BuildCountsAnEventSentAcrossTheCutoverOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_across_cutover"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	keepCopies(ctx, t, ch.Conn)
	event := testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: "u1", Kind: "purchase", SessionID: uuid.NewString(),
		Auto: map[string]string{"$country": "DE"}, OccurTime: at(t, "2026-12-09T10:05:00Z"),
	}
	testutil.InsertEvents(ctx, t, ch.Conn, event)

	const settle = time.Minute
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Settle: settle,
		Wait: func(_ context.Context, until time.Time) error {
			event.InsertTime = until.Add(-settle)
			event.Auto = map[string]string{"$country": "FR"}
			testutil.InsertEvents(ctx, t, ch.Conn, event)
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if n := count(ctx, t, db, "SELECT count() FROM events WHERE project_id = '"+project+"'"); n != 2 {
		t.Fatalf("events holds %d rows, want both copies of the event", n)
	}
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
	checkCountries(ctx, t, ch.Conn, project, map[string]uint64{"FR": 1})
}

// A month's backfill reads that month's events alone, so a build reads each event once however many
// months there are.
func TestIntegration_BackfillReadsItsMonthAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	var events []testutil.Event
	want := []uint64{10, 20, 30} // by month
	for month, n := range want {
		for i := range n {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: fmt.Sprintf("proj_%d", i%2), DistinctID: "u1", Kind: "page_view", SessionID: uuid.NewString(),
				OccurTime: at(t, "2026-10-09T10:05:00Z").AddDate(0, month, 0),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	if err := ch.Conn.Exec(ctx, "SYSTEM FLUSH LOGS query_log"); err != nil {
		t.Fatalf("flush the query log: %v", err)
	}
	var got []uint64
	if err := ch.Conn.QueryRow(ctx,
		`SELECT groupArray(read_rows) FROM (
			SELECT read_rows FROM system.query_log
			WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND startsWith(query, 'INSERT INTO dashboard_event_rollup_30m')
			ORDER BY event_time_microseconds)`).Scan(&got); err != nil {
		t.Fatalf("read the query log: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the backfills read %v rows, want %v, a month each", got, want)
	}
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

	if err := rollup30m.Drop(ctx, db); err != nil {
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
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Wait: func(context.Context, time.Time) error {
			send()
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	// A build that finished without waiting left the insert to land after it.
	send()
	mustBuilt(ctx, t, db, true)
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

	if err := rollup30m.Drop(ctx, db); err != nil {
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
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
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
	mustBuilt(ctx, t, db, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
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

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	// Every read of system.processes fails, as it does for a user without the
	// grant.
	denied := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"additional_table_filters": "{'system.processes': 'throwIf(1, \\'no grant\\') = 0'}",
	}))
	waited := false
	if err := rollup30m.Build(denied, db, rollup30m.Options{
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
	mustBuilt(ctx, t, db, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-09T10:00:00Z"): 1}, 1)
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

// slowAnswer is a connection on which then happens between a month's rows, which inserted waits for, and ClickHouse's answer.
type slowAnswer struct {
	net.Conn
	inserted func()
	then     func(net.Conn)
	sent     bool
}

func (c *slowAnswer) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if bytes.Contains(p, []byte("INSERT INTO "+rollup30m.Table)) {
		c.inserted()
		c.sent = true
	}
	return n, err
}

// Read is where the driver waits for the answer. Its read_timeout starts only then.
func (c *slowAnswer) Read(p []byte) (int, error) {
	if c.sent {
		c.sent = false
		c.then(c.Conn)
	}
	return c.Conn.Read(p)
}

// Before clickhouse-go 2.53, database/sql sent a statement again when the connection broke, or when the answer took longer than
// the driver's read_timeout, five minutes unless set. ClickHouse keeps what it has inserted by then.
func TestIntegration_BuildInsertsAMonthOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	const project, readTimeout = "proj_once", time.Second
	for _, c := range []struct {
		name  string
		then  func(net.Conn)
		fails bool
	}{
		{"a month that takes long", func(net.Conn) { time.Sleep(readTimeout) }, false},
		{"a connection that breaks", func(conn net.Conn) { _ = conn.Close() }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := t.Context()
			db := open(t, ch)
			insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)

			opts, err := clickhouse.ParseDSN(ch.URL)
			if err != nil {
				t.Fatalf("parse the URL: %v", err)
			}
			opts.ReadTimeout = readTimeout
			var once sync.Once
			opts.DialContext = func(dialCtx context.Context, addr string) (net.Conn, error) {
				conn, err := new(net.Dialer).DialContext(dialCtx, "tcp", addr)
				return &slowAnswer{
					Conn: conn,
					inserted: func() {
						waitUntil(t, "the month's rows", func() bool { return count(ctx, t, db, "SELECT count() FROM "+rollup30m.Table) > 0 })
					},
					then: func(conn net.Conn) { once.Do(func() { c.then(conn) }) },
				}, err
			}
			unlucky := clickhouse.OpenDB(opts)
			defer func() { _ = unlucky.Close() }()

			err = rollup30m.Build(ctx, unlucky, rollup30m.Options{
				Truncate: true,
				Wait:     func(context.Context, time.Time) error { return nil },
			})
			if err == nil {
				checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 1}, 1)
			}
			if (err != nil) != c.fails {
				t.Errorf("Build: %v", err)
			}
			mustBuilt(ctx, t, db, !c.fails)
		})
	}
}

// A pass that reads the rollup tells a rebuild by the finished view's id, which
// no two builds share.
func TestIntegration_RebuildChangesTheBuildID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	buildID := func() string {
		t.Helper()
		query, args, err := rollup30m.BuildIDQuery().Build()
		if err != nil {
			t.Fatalf("build the build id query: %v", err)
		}
		var id string
		if err := db.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
			t.Fatalf("read the build's id: %v", err)
		}
		return id
	}

	before := buildID()
	if before == "" {
		t.Fatal("the build of migration 019 has no id")
	}
	insert(ctx, t, ch.Conn, "proj_build_id", "u1", at(t, "2026-12-01T08:10:00Z"), nil)
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Truncate: true,
		Wait: func(context.Context, time.Time) error {
			if id := buildID(); id != "" {
				t.Errorf("a running build has the id %q, want none", id)
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if after := buildID(); after == "" || after == before {
		t.Errorf("the build's id went from %q to %q, want another", before, after)
	}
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
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	const project = "proj_late_view"

	if err := rollup30m.Drop(ctx, db); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	insert(ctx, t, ch.Conn, project, "u1", at(t, "2026-12-01T08:10:00Z"), nil)
	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Lead: -time.Minute,
		Wait: func(context.Context, time.Time) error {
			t.Error("a build went on with a view created after its cutover")
			return nil
		},
	}); !errors.Is(err, rollup30m.ErrCutoverPassed) {
		t.Fatalf("Build = %v, want ErrCutoverPassed", err)
	}
	mustBuilt(ctx, t, db, false)

	if err := rollup30m.Build(ctx, db, rollup30m.Options{
		Truncate: true,
		Wait:     func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("build with Truncate: %v", err)
	}
	mustBuilt(ctx, t, db, true)
	checkTotals(ctx, t, ch.Conn, project, map[time.Time]uint64{at(t, "2026-12-01T08:00:00Z"): 1}, 1)
}
