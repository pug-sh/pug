package rollup30m_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// holdLock creates r's lock as a live run holds it, under run's id.
func holdLock(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, run string) {
	t.Helper()
	if err := takeLock(ctx, db, r, run); err != nil {
		t.Fatalf("take the lock: %v", err)
	}
}

// captureLogs sends slog's default logger to a buffer until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// takeLock creates r's lock under run's id, dropping any lock first, as a run
// does that takes over a lock a restart emptied.
func takeLock(ctx context.Context, db *sql.DB, r *rollup30m.Rollup, run string) error {
	if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+r.Table()+"_build_lock"); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "CREATE TABLE "+r.Table()+"_build_lock ENGINE = Memory AS SELECT now() AS started, '"+run+"' AS run")
	return err
}

// emptyLock leaves r's lock as a restart of ClickHouse leaves the lock of a run
// it cut off: a Memory table keeps no rows across one, but does keep its
// comment, the id of the server the run took it on.
func emptyLock(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, server string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.Table()+"_build_lock (started DateTime, run String) ENGINE = Memory COMMENT '"+server+"'"); err != nil {
		t.Fatalf("leave an emptied lock: %v", err)
	}
}

// serverID reads the id of db's server, which a lock taken there carries.
func serverID(ctx context.Context, t *testing.T, db *sql.DB) string {
	t.Helper()
	var id string
	if err := db.QueryRowContext(ctx, "SELECT toString(serverUUID())").Scan(&id); err != nil {
		t.Fatalf("read the server's id: %v", err)
	}
	return id
}

// TestIntegration_EmptiedLockIsTakenOver leaves r's lock as a restart of
// ClickHouse leaves it. A build and then a rebuild take it over and finish.
func TestIntegration_EmptiedLockIsTakenOver(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)

			emptyLock(ctx, t, db, r, serverID(ctx, t, db))
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build over an emptied lock: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			emptyLock(ctx, t, db, r, serverID(ctx, t, db))
			writeStaleRow(ctx, t, db, r)
			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild over an emptied lock: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_ALockIsRenamedIntoPlace runs with create_if_not_exists set,
// as a URL or a profile can set it, under which creating a table that exists
// succeeds and leaves it as it was. A run creates its lock under a name of its
// own and renames it into place, which fails while the lock exists whatever
// that setting says. So a rebuild, a build and a drop still refuse beside a run
// that holds the lock, leaving it and the rollup as they were, and so does a
// build that another run beats to an emptied lock, before or after the build
// drops it. A build takes an emptied lock over, and one a killed run left
// staged blocks nothing. A run leaves no staged lock of its own.
func TestIntegration_ALockIsRenamedIntoPlace(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			bg := context.Background()
			db := open(t, ch)
			seedMonths(bg, t, ch.Conn)
			ctx := clickhouse.Context(bg, clickhouse.WithSettings(clickhouse.Settings{"create_if_not_exists": 1}))
			lock := r.Table() + "_build_lock"
			truncate := rollup30m.Options{Truncate: true, Wait: noWait.Wait}
			if err := r.Build(bg, db, truncate); err != nil {
				t.Fatalf("Build: %v", err)
			}
			// heldByOther fails unless the lock still names the other run, then drops it.
			heldByOther := func(t *testing.T) {
				t.Helper()
				if n := count(bg, t, db, "SELECT count() FROM "+lock+" WHERE run = 'other'"); n != 1 {
					t.Errorf("the lock holds %d rows of the run that held it, want 1", n)
				}
				if _, err := db.ExecContext(bg, "DROP TABLE "+lock); err != nil {
					t.Fatalf("drop the lock: %v", err)
				}
			}

			t.Run("held", func(t *testing.T) {
				before := perKey(bg, t, db, r, r.Table())
				holdLock(bg, t, db, r, "other")
				for _, run := range []struct {
					name string
					run  func() error
				}{
					{"drop", func() error { return r.Drop(ctx, db) }},
					{"rebuild", func() error { return r.Rebuild(ctx, db, noWait) }},
					{"build", func() error { return r.Build(ctx, db, truncate) }},
				} {
					if err := run.run(); !errors.Is(err, rollup30m.ErrBuildRunning) {
						t.Errorf("%s = %v, want ErrBuildRunning", run.name, err)
					}
				}
				mustBuilt(bg, t, db, r, true)
				if got := perKey(bg, t, db, r, r.Table()); got != before {
					t.Errorf("the refused runs changed the rollup:\n got %s\nwant %s", got, before)
				}
				if n := stagedLocks(bg, t, db, r); n != 0 {
					t.Errorf("the refused runs left %d staged locks", n)
				}
				heldByOther(t)
			})

			t.Run("emptied", func(t *testing.T) {
				emptyLock(bg, t, db, r, serverID(bg, t, db))
				if err := r.Build(ctx, db, truncate); err != nil {
					t.Fatalf("Build over an emptied lock: %v", err)
				}
				matchesFreshBuild(bg, t, db, r)
				noLeftovers(bg, t, db, r)
			})

			// beaten builds over an emptied lock, where take runs as the build drops
			// that lock: before the drop, or once the build has dropped it, before it
			// renames its own into place.
			beaten := func(t *testing.T, before bool, take func()) {
				t.Helper()
				emptyLock(bg, t, db, r, serverID(bg, t, db))
				dropped, taken := false, false
				db := openFaulty(t, func(query string) (bool, error) {
					drop := strings.Contains(query, "IF EMPTY "+lock)
					switch {
					case taken:
					case drop && before, dropped:
						taken = true
						take()
					case drop:
						dropped = true
					}
					return true, nil
				}, ch)
				err := r.Build(ctx, db, truncate)
				if !errors.Is(err, rollup30m.ErrBuildRunning) || !strings.Contains(err.Error(), "DROP TABLE "+lock) {
					t.Errorf("Build = %v, want ErrBuildRunning naming DROP TABLE %s", err, lock)
				}
				if err != nil && strings.Contains(err.Error(), "0001-01-01") {
					t.Errorf("the refusal dates a run whose start it can't read: %v", err)
				}
				if !taken {
					t.Fatal("the build never dropped the emptied lock")
				}
				if n := stagedLocks(bg, t, db, r); n != 0 {
					t.Errorf("the refused build left %d staged locks", n)
				}
			}
			takeOther := func() {
				if err := takeLock(bg, db, r, "other"); err != nil {
					t.Errorf("take the lock: %v", err)
				}
			}

			t.Run("emptied, then taken by another run", func(t *testing.T) {
				beaten(t, false, takeOther)
				mustBuilt(bg, t, db, r, true)
				heldByOther(t)
			})

			t.Run("emptied, then taken by another run before this one drops it", func(t *testing.T) {
				beaten(t, true, takeOther)
				mustBuilt(bg, t, db, r, true)
				heldByOther(t)
			})

			t.Run("a staged lock a killed run left", func(t *testing.T) {
				stray := lock + "_0123456789abcdef"
				if _, err := db.ExecContext(bg, "CREATE TABLE "+stray+" ENGINE = Memory AS SELECT now() AS started, '0123456789abcdef' AS run"); err != nil {
					t.Fatalf("leave a staged lock: %v", err)
				}
				if err := r.Build(ctx, db, truncate); err != nil {
					t.Fatalf("Build beside a staged lock a killed run left: %v", err)
				}
				matchesFreshBuild(bg, t, db, r)
				if n := tablesNamed(bg, t, db, stray); n != 1 {
					t.Errorf("the build dropped a staged lock it didn't create")
				}
				if _, err := db.ExecContext(bg, "DROP TABLE "+stray); err != nil {
					t.Fatalf("drop the staged lock: %v", err)
				}
				noLeftovers(bg, t, db, r)
			})
		})
	}
}

// TestIntegration_AnotherServersLockStays leaves r's lock as a ClickHouse
// service of several servers shows one taken on another of them: the table is
// there, under that server's id, but a Memory table's row stays on the server
// that wrote it. A rebuild, a build and a drop refuse, naming that server and the
// way out, rather than take it for one a restart emptied.
func TestIntegration_AnotherServersLockStays(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			lock, server := r.Table()+"_build_lock", uuid.NewString()
			emptyLock(ctx, t, db, r, server)

			for _, run := range []struct {
				name string
				run  func() error
			}{
				{"rebuild", func() error { return r.Rebuild(ctx, db, noWait) }},
				{"build", func() error { return r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}) }},
				{"drop", func() error { return r.Drop(ctx, db) }},
			} {
				err := run.run()
				if !errors.Is(err, rollup30m.ErrBuildRunning) {
					t.Errorf("%s = %v, want ErrBuildRunning", run.name, err)
					continue
				}
				for _, name := range []string{server, "DROP TABLE " + lock} {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("the %s's refusal doesn't name %s: %v", run.name, name, err)
					}
				}
			}
			if n := count(ctx, t, db, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = '"+lock+"' AND comment = '"+server+"'"); n != 1 {
				t.Error("the other server's lock is gone")
			}
			mustBuilt(ctx, t, db, r, true)
		})
	}
}

// TestIntegration_ARunThatLosesItsLockStops takes the lock from a running build,
// a running rebuild and a running drop, as a run does that finds the lock
// emptied by a restart of ClickHouse the first run outlived. Each stops at its
// next step, before it writes again, with ErrLockLost, and leaves the lock to
// the run that took it: the build before its backfill, the rebuild before it
// touches the live table, and the drop before it clears anything. The rebuild
// leaves that run its copy too, and logs the drops to run once no run is going.
func TestIntegration_ARunThatLosesItsLockStops(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			lockedByOther := func(t *testing.T) {
				t.Helper()
				if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()+"_build_lock WHERE run = 'other'"); n != 1 {
					t.Errorf("the lock holds %d rows of the run that took it, want 1", n)
				}
				if _, err := db.ExecContext(ctx, "DROP TABLE "+r.Table()+"_build_lock"); err != nil {
					t.Fatalf("drop the lock: %v", err)
				}
			}

			t.Run("build", func(t *testing.T) {
				err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: func(context.Context, time.Time) error {
					return takeLock(ctx, db, r, "other")
				}})
				if !errors.Is(err, rollup30m.ErrLockLost) {
					t.Fatalf("Build = %v, want ErrLockLost", err)
				}
				if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()); n != 0 {
					t.Errorf("%s holds %d rows, want none: the backfill ran without the lock", r.Table(), n)
				}
				mustBuilt(ctx, t, db, r, false)
				lockedByOther(t)
			})

			t.Run("rebuild", func(t *testing.T) {
				if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
					t.Fatalf("Build: %v", err)
				}
				before := perKey(ctx, t, db, r, r.Table())
				rollup30m.SetAfterStep(t, func(n int) error {
					if n == 3 {
						return takeLock(ctx, db, r, "other")
					}
					return nil
				})
				logs := captureLogs(t)
				if err := r.Rebuild(ctx, db, noWait); !errors.Is(err, rollup30m.ErrLockLost) {
					t.Fatalf("Rebuild = %v, want ErrLockLost", err)
				}
				if got := perKey(ctx, t, db, r, r.Table()); got != before {
					t.Errorf("the live table changed:\n got %s\nwant %s", got, before)
				}
				if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv"); n != 2 {
					t.Errorf("%d of the copy and its view remain, want both: the run that took the lock may own them", n)
				}
				for _, drop := range []string{"DROP VIEW IF EXISTS " + r.Table() + "_next_mv", "DROP TABLE IF EXISTS " + r.Table() + "_next"} {
					if !strings.Contains(logs.String(), drop) {
						t.Errorf("the logs don't name %s:\n%s", drop, logs)
					}
				}
				mustBuilt(ctx, t, db, r, true)
				lockedByOther(t)
			})

			t.Run("drop", func(t *testing.T) {
				before := perKey(ctx, t, db, r, r.Table())
				rollup30m.SetAfterTake(t, func() error { return takeLock(ctx, db, r, "other") })
				if err := r.Drop(ctx, db); !errors.Is(err, rollup30m.ErrLockLost) {
					t.Fatalf("Drop = %v, want ErrLockLost", err)
				}
				if got := perKey(ctx, t, db, r, r.Table()); got != before {
					t.Errorf("the table changed:\n got %s\nwant %s", got, before)
				}
				mustBuilt(ctx, t, db, r, true)
				lockedByOther(t)
			})
		})
	}
}

// TestIntegration_CanceledRunDropsItsLock cancels a build in its wait and a
// rebuild after its backfill, as a stop by signal does. Each returns the
// cancellation and drops its lock on the way out, and the rebuild its copy and
// the copy's view, though its context is done.
func TestIntegration_CanceledRunDropsItsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			bg := context.Background()
			db := open(t, ch)
			seedMonths(bg, t, ch.Conn)
			unlocked := func(t *testing.T) {
				t.Helper()
				if n := tablesNamed(bg, t, db, r.Table()+"_build_lock"); n != 0 {
					t.Errorf("the canceled run left its lock")
				}
			}

			t.Run("build", func(t *testing.T) {
				ctx, cancel := context.WithCancel(bg)
				defer cancel()
				err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: func(ctx context.Context, _ time.Time) error {
					cancel()
					return ctx.Err()
				}})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Build = %v, want the cancellation", err)
				}
				unlocked(t)
			})

			t.Run("rebuild", func(t *testing.T) {
				if err := r.Build(bg, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
					t.Fatalf("Build: %v", err)
				}
				ctx, cancel := context.WithCancel(bg)
				defer cancel()
				rollup30m.SetAfterStep(t, func(n int) error {
					if n == 4 {
						cancel()
					}
					return nil
				})
				if err := r.Rebuild(ctx, db, noWait); !errors.Is(err, context.Canceled) {
					t.Fatalf("Rebuild = %v, want the cancellation", err)
				}
				unlocked(t)
				if n := tablesNamed(bg, t, db, r.Table()+"_next", r.Table()+"_next_mv"); n != 0 {
					t.Errorf("the canceled rebuild left %d of its copy and the copy's view", n)
				}
			})
		})
	}
}
