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

// TestIntegration_EmptiedLockIsTakenOver leaves r's lock as a restart of
// ClickHouse leaves it: a Memory table keeps no rows across one, so the lock
// of a run the restart cut off is empty. A build and then a rebuild take it
// over and finish.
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
			emptyLock := func() {
				t.Helper()
				if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.Table()+"_build_lock (started DateTime, run String) ENGINE = Memory"); err != nil {
					t.Fatalf("leave an emptied lock: %v", err)
				}
			}

			emptyLock()
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build over an emptied lock: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			emptyLock()
			writeStaleRow(ctx, t, db, r)
			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild over an emptied lock: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_ARunThatLosesItsLockStops takes the lock from a running build
// and a running rebuild, as a run does that finds the lock emptied by a restart
// of ClickHouse the first run outlived. Each stops at its next step, before it
// writes again, with ErrLockLost, and leaves the lock to the run that took it:
// the build before its backfill, and the rebuild before it touches the live
// table. The rebuild leaves that run its copy too, and logs the drops to run
// once no run is going.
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
