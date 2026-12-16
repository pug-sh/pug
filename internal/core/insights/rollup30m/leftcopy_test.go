package rollup30m_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegration_DropLeftCopyDropsTheOldTableASwapLeft leaves what a rebuild
// leaves when another run takes its lock over once it has swapped its copy in:
// the old table under the copy's name, with a row the rebuild left out, and the
// copy's view writing into it, since the rebuild's own cleanup drops nothing
// without the lock. DropLeftCopy leaves both while the other run holds the
// lock, and drops both once none does, with SYNC, so no data waits on disk and
// inserts go on. With nothing left it takes no lock.
func TestIntegration_DropLeftCopyDropsTheOldTableASwapLeft(t *testing.T) {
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
			copyTable, copyView, lock := r.CopyTable(), r.Table()+"_next_mv", r.Table()+"_build_lock"
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 7 {
					return takeLock(ctx, db, r, "other")
				}
				return nil
			})
			if err := r.Rebuild(ctx, db, noWait); !errors.Is(err, rollup30m.ErrSwapped) {
				t.Fatalf("Rebuild = %v, want ErrSwapped", err)
			}
			if n := tablesNamed(ctx, t, db, copyTable, copyView); n != 2 {
				t.Fatalf("%d of %s and %s after the swap, want both", n, copyTable, copyView)
			}
			if n := count(ctx, t, db, "SELECT count() FROM "+copyTable+" WHERE project_id = 'proj_stale'"); n != 1 {
				t.Fatalf("the old table holds %d of the rows the rebuild left out, want 1", n)
			}

			if err := r.DropLeftCopy(ctx, db); !errors.Is(err, rollup30m.ErrBuildRunning) {
				t.Fatalf("DropLeftCopy while another run holds the lock = %v, want ErrBuildRunning", err)
			}
			if n := tablesNamed(ctx, t, db, copyTable, copyView); n != 2 {
				t.Fatalf("DropLeftCopy dropped while another run held the lock: %d of %s and %s remain", n, copyTable, copyView)
			}

			if _, err := db.ExecContext(ctx, "DROP TABLE "+lock); err != nil {
				t.Fatalf("drop the other run's lock: %v", err)
			}
			if err := r.DropLeftCopy(ctx, db); err != nil {
				t.Fatalf("DropLeftCopy: %v", err)
			}
			noLeftovers(ctx, t, db, r)
			if n := count(ctx, t, db, "SELECT count() FROM system.dropped_tables WHERE database = currentDatabase() AND table = '"+
				copyTable+"'"); n != 0 {
				t.Errorf("%s's data waits on disk: it dropped without SYNC", copyTable)
			}
			if err := insertTypedErr(ctx, ch.Conn, "proj_swap", typed{kind: "play", at: "2026-12-09T10:05:00Z"}); err != nil {
				t.Errorf("insert after DropLeftCopy: %v", err)
			}

			rollup30m.SetAfterTake(t, func() error {
				t.Error("DropLeftCopy took the lock with nothing left to drop")
				return nil
			})
			if err := r.DropLeftCopy(ctx, db); err != nil {
				t.Errorf("DropLeftCopy with nothing left: %v", err)
			}
		})
	}
}

// TestIntegration_DropLeftCopySendsNoDeadline runs DropLeftCopy under a pass's
// deadline, with a copy left and then with none. clickhouse-go sends a
// context's deadline on every statement as max_execution_time, which a profile
// that caps max_execution_time refuses past its cap and one that fixes it
// refuses always, so none of its statements may send one, the lookup before
// the lock included.
func TestIntegration_DropLeftCopySendsNoDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.CopyTable()+" AS "+r.Table()); err != nil {
				t.Fatalf("leave a copy: %v", err)
			}
			run := openURL(t, ch.URL, url.Values{"log_comment": {"left-copy-deadline"}})
			pass, cancel := context.WithTimeout(ctx, 4*time.Hour)
			defer cancel()
			for _, left := range []string{"a copy", "nothing"} {
				if err := r.DropLeftCopy(pass, run); err != nil {
					t.Fatalf("DropLeftCopy with %s left: %v", left, err)
				}
			}
			if n := tablesNamed(ctx, t, db, r.CopyTable()); n != 0 {
				t.Fatal("the copy stayed")
			}
			if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
				t.Fatalf("flush logs: %v", err)
			}
			var sent []string
			if err := db.QueryRowContext(ctx, "SELECT groupArray(Settings['max_execution_time']) FROM system.query_log"+
				" WHERE current_database = currentDatabase() AND log_comment = 'left-copy-deadline' AND type = 'QueryStart'").Scan(&sent); err != nil {
				t.Fatalf("read DropLeftCopy's statements: %v", err)
			}
			if len(sent) == 0 || slices.ContainsFunc(sent, func(v string) bool { return v != "" }) {
				t.Errorf("DropLeftCopy's statements sent max_execution_time %q, want none", sent)
			}
		})
	}
}
