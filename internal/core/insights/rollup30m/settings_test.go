package rollup30m_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// expiring is a context with a deadline, an hour off, that passes when its
// test calls expire, as a deadline does: Done closes, and Err is
// DeadlineExceeded. A test expires it at the point it means to exercise.
type expiring struct {
	context.Context
	at   time.Time
	done chan struct{}
	once sync.Once
}

func newExpiring(parent context.Context) *expiring {
	return &expiring{Context: parent, at: time.Now().Add(time.Hour), done: make(chan struct{})}
}

func (e *expiring) Deadline() (time.Time, bool) { return e.at, true }

func (e *expiring) Done() <-chan struct{} { return e.done }

func (e *expiring) Err() error {
	select {
	case <-e.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (e *expiring) expire() { e.once.Do(func() { close(e.done) }) }

// insertRunning reports whether a month's INSERT into table is running.
func insertRunning(ctx context.Context, db *sql.DB, table string) (bool, error) {
	var n uint64
	err := db.QueryRowContext(ctx, "SELECT count() FROM system.processes WHERE current_database = currentDatabase()"+
		" AND startsWith(query, 'INSERT INTO "+table+" (')").Scan(&n)
	return n > 0, err
}

// TestIntegration_ACallersDeadlineStopsTheRun builds under a caller's deadline
// that passes once the month's INSERT, slowed to three seconds, is running.
// The run sends that deadline on to no statement, but stops at it all the
// same: ClickHouse cancels the INSERT rather than finishing it, and the run
// doesn't blame the month's own deadline.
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

		// The deadline passes once the month's INSERT is running, which the
		// watch reports on started, or its read failed.
		dctx := newExpiring(ctx)
		stop := make(chan struct{})
		started := make(chan error, 1)
		go func() {
			defer dctx.expire()
			for {
				running, err := insertRunning(ctx, db, r.Table())
				switch {
				case err != nil:
					started <- err
					return
				case running:
					started <- nil
					return
				}
				select {
				case <-stop:
					started <- errors.New("no INSERT ran")
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}()
		err := r.Build(dctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
		close(stop)
		if watch := <-started; watch != nil {
			t.Fatalf("Build = %v, before its month's INSERT started: %v", err, watch)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Build = %v, want it stopped at the caller's deadline", err)
		}
		if strings.Contains(err.Error(), "--max-execution-time") {
			t.Errorf("the error blames the month's own deadline: %v", err)
		}
		if n := tablesNamed(ctx, t, db, r.Table()+"_build_lock"); n != 0 {
			t.Error("the build left its lock")
		}
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			running, err := insertRunning(ctx, db, r.Table())
			if err != nil {
				t.Fatalf("read the running INSERTs: %v", err)
			}
			if !running {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the month's INSERT still runs 30 seconds after the run stopped")
			}
		}
		if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
			t.Fatalf("flush logs: %v", err)
		}
		if n := count(ctx, t, db, "SELECT count() FROM system.query_log WHERE current_database = currentDatabase()"+
			" AND type = 'QueryFinish' AND startsWith(query, 'INSERT INTO "+r.Table()+" (')"); n != 0 {
			t.Errorf("ClickHouse finished the month's INSERT %d times after the caller's deadline passed", n)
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
// alone, but for the reads of events' floors, which apply the deletes still
// running, as the INSERTs do. Every one of them throws past a limit. The drops
// of the copy, and then of the old table, lift ClickHouse's limit on the size
// of a table it drops. Every setting a statement of the run sends, beyond the
// connection's own, is one whose limits the run reads from the user's profile,
// so a profile that would refuse it refuses the run before it changes
// anything.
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
			if _, err := openWith(t, ch, "log_comment", "rollup-own").ExecContext(ctx, "SELECT 1"); err != nil {
				t.Fatalf("read the connection's own settings: %v", err)
			}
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
				{"the reads of events' floors", "SELECT project_id, toUnixTimestamp64Milli(min(occur_time)) FROM events", "1", false},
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

			var drops, lifted uint64
			if err := db.QueryRowContext(ctx, "SELECT count(), countIf(Settings['max_table_size_to_drop'] = '0')"+run+" AND startsWith(query, ?)",
				"DROP TABLE IF EXISTS "+r.Table()+"_next").Scan(&drops, &lifted); err != nil {
				t.Fatalf("read the drops of the copy: %v", err)
			}
			if drops != 2 || lifted != drops {
				t.Errorf("%d of %d drops of the copy lift the size limit, want 2 of 2", lifted, drops)
			}

			names := "SELECT arraySort(arrayDistinct(arrayFlatten(groupArray(mapKeys(Settings)))))"
			var own, sent []string
			if err := db.QueryRowContext(ctx, names+" FROM system.query_log WHERE current_database = currentDatabase()"+
				" AND log_comment = 'rollup-own' AND type = 'QueryStart'").Scan(&own); err != nil {
				t.Fatalf("read the connection's own settings: %v", err)
			}
			if err := db.QueryRowContext(ctx, names+run).Scan(&sent); err != nil {
				t.Fatalf("read the settings the run sent: %v", err)
			}
			for _, name := range sent {
				if !slices.Contains(own, name) && !slices.Contains(rollup30m.ProfileSettings, name) {
					t.Errorf("the run sends %s, whose limits it doesn't read from the user's profile", name)
				}
			}
		})
	}
}
