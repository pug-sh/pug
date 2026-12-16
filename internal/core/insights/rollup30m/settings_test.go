package rollup30m_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestWithoutDeadlineHidesOnlyTheDeadline checks the context a run hands its
// statements: it reports no deadline, which clickhouse-go would send on as
// max_execution_time, and is done the moment its caller's is, with the
// caller's error and cause.
func TestWithoutDeadlineHidesOnlyTheDeadline(t *testing.T) {
	parent, cancel := context.WithCancelCause(context.Background())
	parent, stop := context.WithTimeout(parent, time.Hour)
	defer stop()
	ctx := rollup30m.WithoutDeadline(parent)
	if d, ok := ctx.Deadline(); ok {
		t.Errorf("Deadline = %s, want none", d)
	}
	cause := errors.New("the caller gave up")
	cancel(cause)
	select {
	case <-ctx.Done():
	default:
		t.Fatal("the caller's cancel left the context going")
	}
	if !errors.Is(ctx.Err(), context.Canceled) || !errors.Is(context.Cause(ctx), cause) {
		t.Errorf("Err = %v and Cause = %v, want the caller's", ctx.Err(), context.Cause(ctx))
	}
}

// TestIntegration_ACallersDeadlineStopsTheRun builds under a caller's deadline
// of a second, with each month's INSERT slowed to three. The run sends that
// deadline on to no statement, but stops at it all the same, and doesn't blame
// the month's own deadline.
func TestIntegration_ACallersDeadlineStopsTheRun(t *testing.T) {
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

		dctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		err := r.Build(dctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Build = %v, want it stopped at the caller's deadline", err)
		}
		if strings.Contains(err.Error(), "--max-execution-time") {
			t.Errorf("the error blames the month's own deadline: %v", err)
		}
		if n := tablesNamed(ctx, t, db, r.Table()+"_build_lock"); n != 0 {
			t.Error("the build left its lock")
		}
	})
}

// TestIntegration_ARunSendsItsSettings rebuilds under a caller's deadline of
// two hours, with a cut made during it, and reads what each of its statements
// sent from system.query_log. Only the months' INSERTs carry
// max_execution_time, from their own deadline. They read events with the
// deletes still running applied, leave the query condition cache alone, spill
// their GROUP BY at half the default memory cap, and turn the merge on insert
// off.
// The reads the run acts on read parts as they stand and leave the cache
// alone. Every one of them throws past a limit.
func TestIntegration_ARunSendsItsSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	modes := "['read_overflow_mode', 'read_overflow_mode_leaf', 'group_by_overflow_mode', 'sort_overflow_mode'," +
		" 'result_overflow_mode', 'timeout_overflow_mode', 'timeout_overflow_mode_leaf', 'set_overflow_mode'," +
		" 'join_overflow_mode', 'transfer_overflow_mode', 'distinct_overflow_mode']"
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedFloors(ctx, t, ch.Conn)
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 4 {
					return deletes(ctx, db, true, cutEvents(), cutRollup(r.Table()))
				}
				return nil
			})
			dctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
			defer cancel()
			if err := r.Rebuild(dctx, openWith(t, ch, "log_comment", "rollup-run"), noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
				t.Fatalf("flush logs: %v", err)
			}
			const run = " FROM system.query_log WHERE current_database = currentDatabase() AND log_comment = 'rollup-run' AND type = 'QueryStart'"

			var timed []string
			if err := db.QueryRowContext(ctx, "SELECT groupArray(query)"+run+
				" AND Settings['max_execution_time'] != '' AND NOT startsWith(query, 'INSERT INTO ')").Scan(&timed); err != nil {
				t.Fatalf("read the statements with a time limit: %v", err)
			}
			if len(timed) != 0 {
				t.Errorf("%d statements besides the months' INSERTs carry max_execution_time:\n%s", len(timed), strings.Join(timed, "\n"))
			}

			for _, c := range []struct {
				statement, prefix, onTheFly string
				timed                       bool
			}{
				{"the months' INSERTs", "INSERT INTO " + r.Table() + "_next (", "1", true},
				{"the floor reads", "SELECT project_id, min(bucket) FROM ", "0", false},
				{"the mutation reads", "SELECT mutation_id, command, latest_fail_reason, parts_to_do FROM system.mutations", "0", false},
				{"the read of the months", "SELECT DISTINCT toYYYYMM(occur_time, 'UTC')", "0", false},
				{"the read of the columns", "SELECT name, type FROM system.columns", "0", false},
				{"the read of the copy's UUID", "SELECT toString(uuid) FROM system.tables", "0", false},
			} {
				var n, sent, timed uint64
				if err := db.QueryRowContext(ctx, "SELECT count(),"+
					" countIf(Settings['apply_mutations_on_fly'] = ? AND Settings['use_query_condition_cache'] = '0'"+
					" AND arrayAll(m -> Settings[m] = 'throw', "+modes+")),"+
					" countIf(Settings['max_execution_time'] != '')"+run+" AND startsWith(query, ?)",
					c.onTheFly, c.prefix).Scan(&n, &sent, &timed); err != nil {
					t.Fatalf("read %s: %v", c.statement, err)
				}
				switch {
				case n == 0:
					t.Errorf("found none of %s", c.statement)
				case sent != n:
					t.Errorf("%d of %d of %s sent their settings", sent, n, c.statement)
				case c.timed && timed != n:
					t.Errorf("%d of %d of %s carry their own max_execution_time", timed, n, c.statement)
				}
			}

			var inserts, spill uint64
			if err := db.QueryRowContext(ctx, "SELECT count(),"+
				" countIf(Settings['max_bytes_before_external_group_by'] = ? AND Settings['optimize_on_insert'] = '0')"+run+" AND startsWith(query, ?)",
				strconv.FormatUint(rollup30m.DefaultMaxMemory/2, 10), "INSERT INTO "+r.Table()+"_next (").Scan(&inserts, &spill); err != nil {
				t.Fatalf("read the months' INSERTs: %v", err)
			}
			if spill != inserts {
				t.Errorf("%d of %d of the months' INSERTs spill their GROUP BY at half the default cap with the merge on insert off", spill, inserts)
			}
		})
	}
}
