package rollup30m_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// swapRollups are the rollups a rebuild swaps a copy in for.
var swapRollups = []*rollup30m.Rollup{rollup30m.Numeric}

// TestRebuildRefusesTruncate pins that Rebuild, which swaps a copy in so readers
// keep a complete table, refuses Truncate, an in-place rebuild that empties the
// table under them, before it touches the database.
func TestRebuildRefusesTruncate(t *testing.T) {
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		err := r.Rebuild(t.Context(), nil, rollup30m.Options{Truncate: true})
		if err == nil || !strings.Contains(err.Error(), "Build") {
			t.Errorf("%s: Rebuild with Truncate = %v, want a refusal that names Build", r.Table(), err)
		}
	}
}

// TestBuildsRefuseANegativeMaxExecutionTime pins that Build and Rebuild refuse
// a negative MaxExecutionTime before they touch the database: with a nil one,
// a run that got further would panic. A build with Truncate would otherwise
// empty the rollup, then stop at its first month.
func TestBuildsRefuseANegativeMaxExecutionTime(t *testing.T) {
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		opts := rollup30m.Options{MaxExecutionTime: -time.Second}
		if err := r.Rebuild(t.Context(), nil, opts); err == nil || !strings.Contains(err.Error(), "negative") {
			t.Errorf("%s: Rebuild = %v, want a refusal of the negative time", r.Table(), err)
		}
		opts.Truncate = true
		if err := r.Build(t.Context(), nil, opts); err == nil || !strings.Contains(err.Error(), "negative") {
			t.Errorf("%s: Build with Truncate = %v, want a refusal of the negative time", r.Table(), err)
		}
	}
}

// perKeyReads are each rollup's keys and the aggregates that read its rows per
// key, adding up unmerged parts the way insights does.
var perKeyReads = map[*rollup30m.Rollup]struct{ keys, aggs string }{
	rollup30m.Numeric: {rollup30m.NumericKeys, "sum(cnt), sum(value_sum), min(value_min), max(value_max)"},
}

// noWait stands in for waiting out the settle.
var noWait = rollup30m.Options{Wait: func(context.Context, time.Time) error { return nil }}

// errStop stops a rebuild after a step.
var errStop = errors.New("stopped")

// perKey returns r's rows per key read from from, a table or a subquery, as
// sorted text.
func perKey(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, from string) string {
	t.Helper()
	read := perKeyReads[r]
	var s string
	if err := db.QueryRowContext(ctx,
		"SELECT toString(arraySort(groupArray(row))) FROM (SELECT tuple("+read.keys+", "+read.aggs+") AS row FROM "+from+
			" GROUP BY "+read.keys+")").Scan(&s); err != nil {
		t.Fatalf("read %s per key: %v", from, err)
	}
	return s
}

// matchesFreshBuild fails unless r's table holds, key for key, what its view's
// query reads from events now.
func matchesFreshBuild(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) {
	t.Helper()
	want := perKey(ctx, t, db, r, "("+r.ViewQuery("")+")")
	if want == "[]" {
		t.Fatal("events hold nothing to compare")
	}
	if got := perKey(ctx, t, db, r, r.Table()); got != want {
		t.Errorf("%s doesn't match a fresh build:\n got %s\nwant %s", r.Table(), got, want)
	}
}

// tablesNamed counts the database's tables and views among names.
func tablesNamed(ctx context.Context, t *testing.T, db *sql.DB, names ...string) uint64 {
	t.Helper()
	return count(ctx, t, db, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name IN ('"+
		strings.Join(names, "', '")+"')")
}

// stagedLocks counts r's staged locks, the tables named <lock>_<run> a run
// creates its lock under before it renames it into place.
func stagedLocks(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) uint64 {
	t.Helper()
	return count(ctx, t, db, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND startsWith(name, '"+r.Table()+"_build_lock_')")
}

// noLeftovers fails if a rebuild's copy, the copy's view, the lock or a staged
// lock remains.
func noLeftovers(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) {
	t.Helper()
	t.Run("no leftovers", func(t *testing.T) {
		if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", r.Table()+"_build_lock"); n != 0 {
			t.Errorf("%d of %s_next, %s_next_mv and %s_build_lock remain", n, r.Table(), r.Table(), r.Table())
		}
		if n := stagedLocks(ctx, t, db, r); n != 0 {
			t.Errorf("%d staged locks, %s_build_lock_<run>, remain", n, r.Table())
		}
	})
}

// writeStaleRow writes a row into r's live table that no build of events makes,
// as a table built by an older query holds. A rebuild swaps in a copy built from
// events, which holds no such row, so a test that finds the row gone knows the
// rebuild ran: the live view alone would have kept the table matching a fresh
// build without one.
func writeStaleRow(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "INSERT INTO "+r.Table()+
		" (project_id, bucket, kind) VALUES ('proj_stale', toDateTime('2026-10-01 00:00:00', 'UTC'), 'stale')"); err != nil {
		t.Fatalf("write a stale row: %v", err)
	}
}

// seedMonths writes typed events over three UTC months, with bots and two
// kinds. Their values are integers, which add exactly in any order.
func seedMonths(ctx context.Context, t *testing.T, conn driver.Conn) {
	t.Helper()
	if err := insertTypedErr(ctx, conn, "proj_swap", seed...); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

var seed = []typed{
	{kind: "play", at: "2026-10-03T10:10:00Z", custom: props("dur", i64(4))},
	{kind: "tap", at: "2026-10-20T23:50:00Z", custom: props("dur", i64(1), "n", i64(2))},
	{kind: "play", at: "2026-11-05T08:00:00Z", bot: true, custom: props("dur", i64(9))},
	{kind: "play", at: "2026-11-30T23:59:00Z", custom: props("dur", text("7"))},
	{kind: "tap", at: "2026-12-01T00:05:00Z"},
	{kind: "play", at: "2026-12-02T12:00:00Z", custom: props("dur", i64(3), "x", text("abc"))},
}

// TestIntegration_RebuildMatchesAFreshBuild rebuilds a built rollup over three
// months of events: the swapped-in table matches a fresh build, the rollup is
// still built, and nothing of the rebuild remains.
func TestIntegration_RebuildMatchesAFreshBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			writeStaleRow(ctx, t, db, r)

			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			mustBuilt(ctx, t, db, r, true)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildAppliesTheCodesQuery rebuilds a rollup whose live view
// runs another query, here one that keeps nothing. The rebuild gives the live
// view the code's query, so the table matches a fresh build and keeps taking
// new events.
func TestIntegration_RebuildAppliesTheCodesQuery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.View()+" MODIFY QUERY "+r.ViewQuery("WHERE 0")); err != nil {
				t.Fatalf("alter the view: %v", err)
			}
			seedMonths(ctx, t, ch.Conn)

			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			if err := insertTypedErr(ctx, ch.Conn, "proj_swap",
				typed{kind: "play", at: "2026-12-09T10:05:00Z", custom: props("dur", i64(5))}); err != nil {
				t.Fatalf("insert: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			if q := viewQuery(ctx, t, db, r); strings.Contains(q, "WHERE 0") {
				t.Errorf("the live view kept the old query:\n%s", q)
			}
		})
	}
}

// TestIntegration_RebuildKeepsInsertsFlowing rebuilds under steady sync and
// async inserts, with a batch landing right after each step and ClickHouse's
// clock setting the cutover. No insert fails, and every one reaches the table
// once.
func TestIntegration_RebuildKeepsInsertsFlowing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			writeStaleRow(ctx, t, db, r)

			async := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
				"async_insert": 1, "wait_for_async_insert": 1,
			}))
			var (
				mu     sync.Mutex
				failed []error
			)
			fail := func(err error) {
				mu.Lock()
				defer mu.Unlock()
				failed = append(failed, err)
			}
			base := at(t, "2026-12-09T10:00:00Z")
			batch := func(ctx context.Context, i int) {
				minute := time.Duration(i%60) * time.Minute
				if err := insertTypedErr(ctx, ch.Conn, "proj_swap",
					typed{kind: "play", at: base.Add(minute).Format(time.RFC3339), custom: props("dur", i64(int64(i)))},
					typed{kind: "tap", at: "2026-11-15T08:00:00Z", bot: i%2 == 0},
				); err != nil {
					fail(err)
				}
			}
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					if i%2 == 0 {
						batch(ctx, i)
					} else {
						batch(async, i)
					}
					time.Sleep(20 * time.Millisecond)
				}
			})
			rollup30m.SetAfterStep(t, func(step int) error {
				batch(ctx, 1000+step)
				return nil
			})

			err := r.Rebuild(ctx, db, rollup30m.Options{Lead: 2 * time.Second, Settle: 3 * time.Second})
			close(stop)
			wg.Wait()
			if err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			for _, err := range failed {
				t.Errorf("insert: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildStoppedAtEachStepStartsOver stops a rebuild after each
// of its steps. Events still take inserts, the copy, its view and the lock are
// gone, the error says the copy is live from the exchange (step 7) on, and a
// rerun builds a table that matches a fresh build, leaving nothing behind.
func TestIntegration_RebuildStoppedAtEachStepStartsOver(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		for step := 1; step <= 9; step++ {
			t.Run(fmt.Sprintf("%s/after step %d", r.Table(), step), func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				seedMonths(ctx, t, ch.Conn)
				writeStaleRow(ctx, t, db, r)

				rollup30m.SetAfterStep(t, func(n int) error {
					if n == step {
						return errStop
					}
					return nil
				})
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, errStop) {
					t.Fatalf("Rebuild = %v, want the stop", err)
				}
				if swapped := errors.Is(err, rollup30m.ErrSwapped); swapped != (step >= 7) {
					t.Errorf("Rebuild = %v, swapped %t, want %t", err, swapped, step >= 7)
				}
				if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", r.Table()+"_build_lock"); n != 0 {
					t.Errorf("a stopped rebuild left %d of its copy, the copy's view and its lock", n)
				}
				if err := insertTypedErr(ctx, ch.Conn, "proj_swap",
					typed{kind: "play", at: "2026-12-09T10:05:00Z", custom: props("dur", i64(5))}); err != nil {
					t.Fatalf("insert after the stop: %v", err)
				}

				rollup30m.SetAfterStep(t, func(int) error { return nil })
				if err := r.Rebuild(ctx, db, noWait); err != nil {
					t.Fatalf("rerun: %v", err)
				}
				matchesFreshBuild(ctx, t, db, r)
				mustBuilt(ctx, t, db, r, true)
				noLeftovers(ctx, t, db, r)
			})
		}
	}
}

// TestIntegration_RebuildFailedInItsBackfillDropsItsCopy fails a rebuild in its
// backfill, on a month over the memory cap: the copy's view would otherwise
// write every insert into events into the copy until a rerun. The rebuild drops
// the copy and its view, and its lock, and readers keep the live table.
func TestIntegration_RebuildFailedInItsBackfillDropsItsCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			writeStaleRow(ctx, t, db, r)
			before := perKey(ctx, t, db, r, r.Table())

			err := r.Rebuild(ctx, db, rollup30m.Options{MaxMemoryUsage: 1, Wait: noWait.Wait})
			if err == nil || !strings.Contains(err.Error(), "--max-memory-usage") {
				t.Fatalf("Rebuild under a 1-byte cap = %v, want the backfill's failure", err)
			}
			if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", r.Table()+"_build_lock"); n != 0 {
				t.Errorf("the failed rebuild left %d of its copy, the copy's view and its lock", n)
			}
			if got := perKey(ctx, t, db, r, r.Table()); got != before {
				t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
			}
			mustBuilt(ctx, t, db, r, true)
		})
	}
}

// TestIntegration_RebuildStoppedShowsReadersItsStep stops a rebuild after each
// step and reads the live table, against numeric-rollup.md's table of what
// readers see after a stop (section 6). The live view first runs a query that
// keeps nothing, as an older one might, so the live table holds only a stale
// row, and a new event shows which view wrote where. Stopped before step 5,
// readers see the table untouched and the old query keeps the new event out;
// after steps 5 and 6, the table untouched, which the live view now writes with
// the code's query; from step 7 on, the copy, matching a fresh build that holds
// the new event.
func TestIntegration_RebuildStoppedShowsReadersItsStep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		for step := 1; step <= 9; step++ {
			t.Run(fmt.Sprintf("%s/after step %d", r.Table(), step), func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.View()+" MODIFY QUERY "+r.ViewQuery("WHERE 0")); err != nil {
					t.Fatalf("alter the view: %v", err)
				}
				seedMonths(ctx, t, ch.Conn)
				writeStaleRow(ctx, t, db, r)
				before := perKey(ctx, t, db, r, r.Table())

				rollup30m.SetAfterStep(t, func(n int) error {
					if n == step {
						return errStop
					}
					return nil
				})
				if err := r.Rebuild(ctx, db, noWait); !errors.Is(err, errStop) {
					t.Fatalf("Rebuild = %v, want the stop", err)
				}
				if got := perKey(ctx, t, db, r, r.Table()); step < 7 && got != before {
					t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
				}
				if err := insertTypedErr(ctx, ch.Conn, "proj_late",
					typed{kind: "play", at: "2026-12-09T10:05:00Z", custom: props("dur", i64(5))}); err != nil {
					t.Fatalf("insert after the stop: %v", err)
				}
				late := count(ctx, t, db, "SELECT count() FROM "+r.Table()+" WHERE project_id = 'proj_late'")
				switch {
				case step < 5 && late != 0:
					t.Errorf("the live view's old query wrote %d rows of the new event, want none", late)
				case (step == 5 || step == 6) && late == 0:
					t.Error("the live view didn't write the new event with the code's query")
				case step >= 7:
					matchesFreshBuild(ctx, t, db, r)
				}
			})
		}
	}
}

// TestIntegration_RebuildStartsOverFromALeftoverCopy rebuilds over a copy that
// lost its view, as a stop between step 8, which drops the view, and step 9
// leaves it, should its cleanup fail too. Step 2
// frees the copy's disk at once, since step 1 counted its room as free: a table
// dropped without SYNC keeps its data for 8 minutes, pending removal.
func TestIntegration_RebuildStartsOverFromALeftoverCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.Table()+"_next AS "+r.Table()); err != nil {
				t.Fatalf("leave a copy: %v", err)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO "+r.Table()+"_next SELECT * FROM "+r.Table()); err != nil {
				t.Fatalf("fill the copy: %v", err)
			}
			writeStaleRow(ctx, t, db, r)
			var pending uint64
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 2 {
					pending = count(ctx, t, db, "SELECT count() FROM system.dropped_tables WHERE database = currentDatabase() AND table = '"+
						r.Table()+"_next'")
				}
				return nil
			})

			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			if pending != 0 {
				t.Errorf("step 2 left the copy's data on disk, pending removal")
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildRefuses checks each refusal of step 1, which leave the
// rollup as it was.
func TestIntegration_RebuildRefuses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			truncate := func(t *testing.T, err error) {
				t.Helper()
				if err != nil && !strings.Contains(err.Error(), "--truncate") {
					t.Errorf("the refusal doesn't name --truncate: %v", err)
				}
			}

			// An Ordinary database can't exchange tables. --truncate builds in one.
			t.Run("an Ordinary database", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				seedMonths(ctx, t, ch.Conn)
				name := "ordinary_" + xid.New().String()
				if err := ch.Conn.Exec(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
					"allow_deprecated_database_ordinary": 1,
				})), "CREATE DATABASE "+name+" ENGINE = Ordinary"); err != nil {
					t.Fatalf("create database: %v", err)
				}
				t.Cleanup(func() { _ = ch.Conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" SYNC") })
				for _, q := range []string{
					"CREATE TABLE " + name + ".events AS events",
					"INSERT INTO " + name + ".events SELECT * FROM events",
					"CREATE TABLE " + name + "." + r.Table() + " AS " + r.Table(),
				} {
					if err := ch.Conn.Exec(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				u, err := url.Parse(ch.URL)
				if err != nil {
					t.Fatal(err)
				}
				u.Path = "/" + name
				db, err := sql.Open("clickhouse", u.String())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })

				err = r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrNotAtomic) || !strings.Contains(err.Error(), "Ordinary") {
					t.Fatalf("Rebuild = %v, want ErrNotAtomic naming Ordinary", err)
				}
				truncate(t, err)
				if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
					t.Fatalf("Build with Truncate in an Ordinary database: %v", err)
				}
				matchesFreshBuild(ctx, t, db, r)
			})

			// A Replicated database can exchange tables, but does it on every
			// replica, and the copy's rows are on the one that backfilled it. The
			// engine is faked, since ClickHouse refuses migration 004 in a real one.
			t.Run("a Replicated database", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				rollup30m.SetEngine(t, "Replicated")
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrNotAtomic) || !strings.Contains(err.Error(), "Replicated") {
					t.Fatalf("Rebuild = %v, want ErrNotAtomic naming Replicated", err)
				}
				truncate(t, err)
			})

			t.Run("an unfinished build", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				seedMonths(ctx, t, ch.Conn)
				cutOff := errors.New("cut off")
				if err := r.Build(ctx, db, rollup30m.Options{
					Truncate: true,
					Wait:     func(context.Context, time.Time) error { return cutOff },
				}); !errors.Is(err, cutOff) {
					t.Fatalf("Build = %v, want the wait's error", err)
				}
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrNotBuilt) {
					t.Fatalf("Rebuild = %v, want ErrNotBuilt", err)
				}
				truncate(t, err)
			})

			// Step 5 needs the grant, after the whole backfill, so its want is
			// found before step 2.
			t.Run("no MODIFY QUERY grant", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				rollup30m.SetGrant(t, false)
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrNoModifyQuery) || !strings.Contains(err.Error(), "GRANT ALTER VIEW MODIFY QUERY ON "+r.View()) {
					t.Fatalf("Rebuild = %v, want ErrNoModifyQuery naming the grant", err)
				}
				if n := count(ctx, t, db, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name LIKE '"+r.Table()+"_next%'"); n != 0 {
					t.Errorf("the refused rebuild made %d tables of a copy", n)
				}
			})

			t.Run("too little room", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				rollup30m.SetSpace(t, 100, 60, 0)
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrNoRoom) {
					t.Fatalf("Rebuild = %v, want ErrNoRoom", err)
				}
				truncate(t, err)

				// A copy an earlier rebuild left frees its room in step 2, before
				// step 3 makes the new one.
				rollup30m.SetSpace(t, 100, 60, 20)
				if err := r.Rebuild(ctx, db, noWait); err != nil {
					t.Fatalf("Rebuild with room once a leftover copy goes = %v", err)
				}
			})

			t.Run("columns that differ", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				seedMonths(ctx, t, ch.Conn)
				column := map[*rollup30m.Rollup]rollup30m.Column{
					rollup30m.Numeric: {Name: "value_sum", Type: "SimpleAggregateFunction(sum, Float64)"},
				}[r]
				if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.Table()+" DROP COLUMN "+column.Name); err != nil {
					t.Fatalf("drop %s: %v", column.Name, err)
				}
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrColumnsDiffer) {
					t.Fatalf("Rebuild = %v, want ErrColumnsDiffer", err)
				}
				if !strings.Contains(err.Error(), column.Name) {
					t.Errorf("the refusal doesn't name %s: %v", column.Name, err)
				}

				// Added back, the column comes last: the copy holds the columns in
				// another order than the code's, which the backfill names.
				if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.Table()+" ADD COLUMN "+column.Name+" "+column.Type); err != nil {
					t.Fatalf("add %s back: %v", column.Name, err)
				}
				if err := r.Rebuild(ctx, db, noWait); err != nil {
					t.Fatalf("Rebuild with the columns reordered: %v", err)
				}
				matchesFreshBuild(ctx, t, db, r)
			})

			// Both rollups count events in cnt. Here it loses its aggregate type,
			// which a copy made with CREATE TABLE AS would keep.
			t.Run("a retyped column", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				for _, q := range []string{
					"ALTER TABLE " + r.Table() + " DROP COLUMN cnt",
					"ALTER TABLE " + r.Table() + " ADD COLUMN cnt UInt64",
				} {
					if _, err := db.ExecContext(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrColumnsDiffer) {
					t.Fatalf("Rebuild = %v, want ErrColumnsDiffer", err)
				}
				if !strings.Contains(err.Error(), "cnt from UInt64") {
					t.Errorf("the refusal doesn't name cnt's type: %v", err)
				}
			})

			t.Run("an extra column", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.Table()+" ADD COLUMN stray String"); err != nil {
					t.Fatalf("add stray: %v", err)
				}
				err := r.Rebuild(ctx, db, noWait)
				if !errors.Is(err, rollup30m.ErrColumnsDiffer) {
					t.Fatalf("Rebuild = %v, want ErrColumnsDiffer", err)
				}
				if !strings.Contains(err.Error(), "stray String") {
					t.Errorf("the refusal doesn't name the extra column: %v", err)
				}
			})
		})
	}
}

// TestIntegration_ViewLeavesOutAColumnItsTargetLacks pins how ClickHouse runs a
// view whose query has a column its target lacks, as a rollup's live view does
// once a column is dropped from its table, or when a step 5 that adds one runs
// before its migration altered the table: the view leaves the column out, and
// inserts into events go on.
func TestIntegration_ViewLeavesOutAColumnItsTargetLacks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db := open(t, ch)
	for _, q := range []string{
		"CREATE TABLE scratch_dst (project_id String) ENGINE = MergeTree ORDER BY project_id",
		"CREATE MATERIALIZED VIEW scratch_mv TO scratch_dst AS SELECT project_id FROM events",
		// The way a rebuild's step 5 changes a view's query.
		"ALTER TABLE scratch_mv MODIFY QUERY SELECT project_id, kind FROM events",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := insertTypedErr(ctx, ch.Conn, "proj_scratch", typed{kind: "play", at: "2026-12-09T10:05:00Z"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if n := count(ctx, t, db, "SELECT count() FROM scratch_dst WHERE project_id = 'proj_scratch'"); n != 1 {
		t.Errorf("scratch_dst holds %d rows, want 1", n)
	}
}

// TestIntegration_HeldLockRefusesBuilds holds a rollup's lock as another run
// would. A rebuild, a build and a drop, as a migration's down step runs it, all
// refuse, naming the way out, and leave the table as it was; once the lock is
// gone, the rebuild and the build run.
func TestIntegration_HeldLockRefusesBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			lock := r.Table() + "_build_lock"
			holdLock(ctx, t, db, r, "other")
			rows := count(ctx, t, db, "SELECT count() FROM "+r.Table())

			for name, run := range map[string]func() error{
				"Rebuild": func() error { return r.Rebuild(ctx, db, noWait) },
				"Build":   func() error { return r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}) },
				"Drop":    func() error { return r.Drop(ctx, db) },
			} {
				err := run()
				if !errors.Is(err, rollup30m.ErrBuildRunning) {
					t.Fatalf("%s = %v, want ErrBuildRunning", name, err)
				}
				if !strings.Contains(err.Error(), "DROP TABLE "+lock) {
					t.Errorf("%s's refusal doesn't name DROP TABLE %s: %v", name, lock, err)
				}
			}
			if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()); n != rows {
				t.Errorf("the refusals changed %s: %d rows, want %d", r.Table(), n, rows)
			}
			mustBuilt(ctx, t, db, r, true)

			if _, err := db.ExecContext(ctx, "DROP TABLE "+lock); err != nil {
				t.Fatalf("drop the lock: %v", err)
			}
			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild once the lock is gone: %v", err)
			}
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build once the lock is gone: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_DropRemovesEverything drops a rollup a stopped rebuild left
// with its copy and the copy's view, as a migration's down step does, over a
// lock a restart of ClickHouse emptied, which it takes over. Nothing of the
// rollup's build remains, its table is empty, and inserts go on.
func TestIntegration_DropRemovesEverything(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 3 {
					return errStop
				}
				return nil
			})
			if err := r.Rebuild(ctx, db, noWait); !errors.Is(err, errStop) {
				t.Fatalf("Rebuild = %v, want the stop", err)
			}
			emptyLock(ctx, t, db, r, serverID(ctx, t, db))

			if err := r.Drop(ctx, db); err != nil {
				t.Fatalf("Drop: %v", err)
			}
			if n := tablesNamed(ctx, t, db, r.View(), r.Table()+"_mv_building", r.Table()+"_next", r.Table()+"_next_mv",
				r.Table()+"_build_lock"); n != 0 {
				t.Errorf("%d of the rollup's views, copy and lock remain", n)
			}
			if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()); n != 0 {
				t.Errorf("%s holds %d rows, want 0", r.Table(), n)
			}
			if err := insertTypedErr(ctx, ch.Conn, "proj_swap", typed{kind: "play", at: "2026-12-09T10:05:00Z"}); err != nil {
				t.Errorf("insert after Drop: %v", err)
			}
		})
	}
}
