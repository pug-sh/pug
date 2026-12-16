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

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	return at(t, s).UTC()
}

// TestRisen pins which projects a rebuild deletes rows of, and below which
// bucket, from the floors of the live table before and after: a floor that
// rose across a UTC month start, as retention's cut moves it, deletes below
// that month's start; a project gone, as purge leaves it, deletes below the
// limit, the cutover's bucket, which caps every bound. A floor that fell, as a
// late event's lowers it, or rose within a month, which neither purge nor
// retention does, deletes nothing, and neither does a project new since.
func TestRisen(t *testing.T) {
	limit := utc(t, "2026-12-16T10:30:00Z")
	for _, c := range []struct {
		name          string
		before, after string
		want          string
	}{
		{"unchanged", "2026-03-05T10:00:00Z", "2026-03-05T10:00:00Z", ""},
		{"fell", "2026-03-05T10:00:00Z", "2026-02-20T10:00:00Z", ""},
		{"rose within a month", "2026-03-05T10:00:00Z", "2026-03-20T10:00:00Z", ""},
		{"rose into the next month", "2026-03-05T10:00:00Z", "2026-04-03T08:30:00Z", "2026-04-01T00:00:00Z"},
		{"rose over several months", "2026-01-10T00:00:00Z", "2026-04-03T08:30:00Z", "2026-04-01T00:00:00Z"},
		{"rose onto a month start", "2026-03-05T10:00:00Z", "2026-04-01T00:00:00Z", "2026-04-01T00:00:00Z"},
		{"gone", "2026-03-05T10:00:00Z", "", "2026-12-16T10:30:00Z"},
		{"rose past the limit's month", "2026-11-05T10:00:00Z", "2027-01-02T00:00:00Z", "2026-12-16T10:30:00Z"},
		{"new", "", "2026-03-05T10:00:00Z", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			before, after := map[string]time.Time{}, map[string]time.Time{}
			if c.before != "" {
				before["p"] = utc(t, c.before)
			}
			if c.after != "" {
				after["p"] = utc(t, c.after)
			}
			want := map[string]time.Time{}
			if c.want != "" {
				want["p"] = utc(t, c.want)
			}
			if got := rollup30m.Risen(before, after, limit); !maps.EqualFunc(got, want, time.Time.Equal) {
				t.Errorf("Risen = %v, want %v", got, want)
			}
		})
	}
}

// TestDeleteStatements pins how a rebuild's deletes are cut up: one statement
// per bound, each of at most the chunk's projects, so no statement outgrows
// max_query_size, which 1000 ids are well inside.
func TestDeleteStatements(t *testing.T) {
	nov, dec := utc(t, "2026-11-01T00:00:00Z"), utc(t, "2026-12-16T10:30:00Z")
	got := rollup30m.DeleteStatements("t", map[string]time.Time{
		"a": nov, "b": nov, "c": nov, "d": dec,
	}, 2)
	want := []string{
		"ALTER TABLE t DELETE WHERE project_id IN (?, ?) AND bucket < toDateTime(?, 'UTC') SETTINGS mutations_sync = 0 [a b 1793491200]",
		"ALTER TABLE t DELETE WHERE project_id IN (?) AND bucket < toDateTime(?, 'UTC') SETTINGS mutations_sync = 0 [c 1793491200]",
		"ALTER TABLE t DELETE WHERE project_id IN (?) AND bucket < toDateTime(?, 'UTC') SETTINGS mutations_sync = 0 [d 1797417000]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("DeleteStatements =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The projects of the floor tests: proj_cut loses its October rows to a cut at
// November, the first of a UTC month as retention's always is, proj_gone all
// its rows, as to purge, and proj_keep nothing.
const (
	projCut  = "proj_cut"
	projGone = "proj_gone"
	projKeep = "proj_keep"
	november = "toDateTime('2026-11-01 00:00:00', 'UTC')"
)

// seedFloors writes seed's events, October to December, for each project.
func seedFloors(ctx context.Context, t *testing.T, conn driver.Conn) {
	t.Helper()
	for _, p := range []string{projCut, projGone, projKeep} {
		if err := insertTypedErr(ctx, conn, p, seed...); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
	}
}

// deletes runs ALTER TABLE ... DELETEs on db, waiting for each where sync is
// set, as a test's hook into a rebuild, which returns errors.
func deletes(ctx context.Context, db *sql.DB, sync bool, queries ...string) error {
	mode := "0"
	if sync {
		mode = "2"
	}
	for _, q := range queries {
		if _, err := db.ExecContext(ctx, q+" SETTINGS mutations_sync = "+mode); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// cutEvents and cutRollup delete proj_cut's rows before November, as
// retention does from events and from table.
func cutEvents() string {
	return "ALTER TABLE events DELETE WHERE project_id = '" + projCut + "' AND occur_time < toDateTime64(" + november + ", 3, 'UTC')"
}

func cutRollup(table string) string {
	return "ALTER TABLE " + table + " DELETE WHERE project_id = '" + projCut + "' AND bucket < " + november
}

// purgeFrom deletes every row of proj_gone from table, as purge does.
func purgeFrom(table string) string {
	return "ALTER TABLE " + table + " DELETE WHERE project_id = '" + projGone + "'"
}

// waitForMutations waits until table has no mutation left to do.
func waitForMutations(ctx context.Context, t *testing.T, db *sql.DB, table string) {
	t.Helper()
	waitUntil(t, "the mutations on "+table, func() bool {
		return count(ctx, t, db, "SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = '"+table+"' AND NOT is_done") == 0
	})
}

// stopMerges stops merges and mutations on table until the test ends, which
// holds a mutation queued on it unfinished. It then starts them again and kills
// what the table still holds.
func stopMerges(ctx context.Context, t *testing.T, db *sql.DB, table string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "SYSTEM STOP MERGES "+table); err != nil {
		t.Fatalf("stop merges on %s: %v", table, err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = db.ExecContext(bg, "SYSTEM START MERGES "+table)
		killMutations(bg, db, table)
	})
}

// killMutations kills table's unfinished mutations.
func killMutations(ctx context.Context, db *sql.DB, table string) {
	_, _ = db.ExecContext(ctx, "KILL MUTATION WHERE database = currentDatabase() AND table = '"+table+"' SYNC")
}

// rowsOf counts r's rows of project, before November where early is set.
func rowsOf(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, project string, early bool) uint64 {
	t.Helper()
	q := "SELECT count() FROM " + r.Table() + " WHERE project_id = '" + project + "'"
	if early {
		q += " AND bucket < " + november
	}
	return count(ctx, t, db, q)
}

// keepsProject fails unless r's table holds, key for key, what a fresh build of
// events reads for project.
func keepsProject(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup, project string) {
	t.Helper()
	where := "WHERE project_id = '" + project + "'"
	want := perKey(ctx, t, db, r, "("+r.ViewQuery(where)+")")
	if got := perKey(ctx, t, db, r, "(SELECT * FROM "+r.Table()+" "+where+")"); got != want {
		t.Errorf("%s's rows of %s changed:\n got %s\nwant %s", r.Table(), project, got, want)
	}
}

// TestIntegration_RebuildAppliesDeletesMadeDuringIt deletes rows during a
// rebuild, as retention and purge do, from events and the live table: a cut at
// November of one project, or all of another. Made once the backfill has read
// them (after step 4), the rebuild deletes them from the copy before the swap;
// made after it has done that (after step 6), it deletes them from the live
// table once swapped. Either way the rollup ends matching a fresh build, which
// keeps the rows of a project new since the rebuild began, though they are as
// old as the cut ones.
func TestIntegration_RebuildAppliesDeletesMadeDuringIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		for _, c := range []struct {
			name    string
			step    int
			queries []string
		}{
			{"a cut during the backfill", 4, []string{cutEvents(), cutRollup(r.Table())}},
			{"a purge during the backfill", 4, []string{purgeFrom("events"), purgeFrom(r.Table())}},
			{"a cut before the swap", 6, []string{cutEvents(), cutRollup(r.Table())}},
			{"a purge before the swap", 6, []string{purgeFrom("events"), purgeFrom(r.Table())}},
		} {
			t.Run(r.Table()+"/"+c.name, func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				seedFloors(ctx, t, ch.Conn)

				rollup30m.SetAfterStep(t, func(n int) error {
					if n != c.step {
						return nil
					}
					// Stamped past the cutover, so both views take it.
					insertAt(ctx, t, ch.Conn, "proj_new", "u9", at(t, "2026-10-04T10:00:00Z"), time.Now().Add(time.Hour))
					return deletes(ctx, db, true, c.queries...)
				})
				if err := r.Rebuild(ctx, db, noWait); err != nil {
					t.Fatalf("Rebuild: %v", err)
				}
				waitForMutations(ctx, t, db, r.Table())
				matchesFreshBuild(ctx, t, db, r)
				if n := rowsOf(ctx, t, db, r, "proj_new", false); n == 0 {
					t.Error("the new project's rows are gone")
				}
				noLeftovers(ctx, t, db, r)
			})
		}
	}
}

// TestIntegration_RebuildLeavesOutDeletesRunningOnEvents cuts the live table
// and queues the same cut on events, where it stays unfinished, as retention
// leaves a table it deletes from second. The backfill reads events with the cut
// applied, so the copy, swapped in, holds none of the cut rows, and the other
// projects' rows as a fresh build reads them.
func TestIntegration_RebuildLeavesOutDeletesRunningOnEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedFloors(ctx, t, ch.Conn)
			if err := deletes(ctx, db, true, cutRollup(r.Table())); err != nil {
				t.Fatal(err)
			}
			stopMerges(ctx, t, db, "events")
			if err := deletes(ctx, db, false, cutEvents()); err != nil {
				t.Fatal(err)
			}

			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			if n := rowsOf(ctx, t, db, r, projCut, true); n != 0 {
				t.Errorf("the rollup holds %d of the cut rows", n)
			}
			if n := rowsOf(ctx, t, db, r, projCut, false); n == 0 {
				t.Error("the rollup lost the rows past the cut")
			}
			keepsProject(ctx, t, db, r, projKeep)
		})
	}
}

// TestIntegration_RebuildSeesDeletesRunningOnItsTable queues a cut on the live
// table, where it stays unfinished until the backfill is done, over a URL that
// applies unfinished deletes to every read by default, as a profile can. The
// rebuild reads the live table's floors as its rows stand, so it sees the cut
// finish, and deletes the cut rows from the copy, which read them from events.
func TestIntegration_RebuildSeesDeletesRunningOnItsTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedFloors(ctx, t, ch.Conn)
			stopMerges(ctx, t, db, r.Table())
			if err := deletes(ctx, db, false, cutRollup(r.Table())); err != nil {
				t.Fatal(err)
			}
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 5 {
					_, err := db.ExecContext(ctx, "SYSTEM START MERGES "+r.Table())
					return err
				}
				return nil
			})

			if err := r.Rebuild(ctx, openWith(t, ch, "apply_mutations_on_fly", "1"), noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			if n := rowsOf(ctx, t, db, r, projCut, true); n != 0 {
				t.Errorf("the rollup holds %d of the cut rows", n)
			}
			keepsProject(ctx, t, db, r, projKeep)
		})
	}
}

// TestIntegration_RebuildThrowsWhereALimitCutsAReadShort rebuilds over a URL
// that caps GROUP BY and has a GROUP BY past the cap return what it has, as a
// profile can: at one key, which the read of the live table's floors passes
// with its two projects, and at three, which only October's backfill passes,
// with its five keys. Each read throws instead, so the rebuild fails before the
// swap, and readers keep the live table.
func TestIntegration_RebuildThrowsWhereALimitCutsAReadShort(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		for _, c := range []struct{ read, keys, want string }{
			{"the floors", "1", "floors"},
			{"a month", "3", "backfill 2026-10"},
		} {
			t.Run(r.Table()+"/"+c.read, func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				seedMonths(ctx, t, ch.Conn)
				writeStaleRow(ctx, t, db, r)
				before := perKey(ctx, t, db, r, r.Table())

				limited := openURL(t, ch.URL, url.Values{"max_rows_to_group_by": {c.keys}, "group_by_overflow_mode": {"any"}})
				err := r.Rebuild(ctx, limited, noWait)
				if ex, ok := errors.AsType[*clickhouse.Exception](err); !ok || ex.Code != tooManyRows || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("Rebuild = %v, want ClickHouse's TOO_MANY_ROWS from %s", err, c.read)
				}
				if got := perKey(ctx, t, db, r, r.Table()); got != before {
					t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
				}
				noLeftovers(ctx, t, db, r)
			})
		}
	}
}

// tooManyRows is ClickHouse's error code for a read past a row limit.
const tooManyRows = 158

// failingDelete queues on table a delete whose condition throws on every row,
// as a delete ClickHouse can't carry out does, and waits until
// system.mutations shows it failing. ClickHouse retries it until it is killed
// (killMutations).
func failingDelete(ctx context.Context, db *sql.DB, table string) error {
	if err := deletes(ctx, db, false, "ALTER TABLE "+table+" DELETE WHERE throwIf(project_id != '', 'injected')"); err != nil {
		return err
	}
	for range 100 {
		var n uint64
		if err := db.QueryRowContext(ctx, "SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = ?"+
			" AND NOT is_done AND latest_fail_reason != ''", table).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("the delete on %s didn't fail within 10s", table)
}

// TestIntegration_RebuildRefusesAFailingMutation leaves a delete failing on the
// live table, as a delete ClickHouse can't carry out does. A rebuild would wait
// on it after its whole backfill, so it refuses at step 1, naming it and how to
// drop it, and changes nothing.
func TestIntegration_RebuildRefusesAFailingMutation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			before := perKey(ctx, t, db, r, r.Table())
			t.Cleanup(func() { killMutations(context.Background(), db, r.Table()) })
			if err := failingDelete(ctx, db, r.Table()); err != nil {
				t.Fatal(err)
			}
			done := 0
			rollup30m.SetAfterStep(t, func(n int) error {
				done = n
				return nil
			})

			err := r.Rebuild(ctx, db, noWait)
			if !errors.Is(err, rollup30m.ErrMutationFailing) {
				t.Fatalf("Rebuild = %v, want the failing mutation refused", err)
			}
			for _, want := range []string{"mutation_", "throwIf", "injected", "KILL MUTATION"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal doesn't name %q: %v", want, err)
				}
			}
			if done != 0 {
				t.Errorf("the rebuild finished step %d, want none", done)
			}
			if got := perKey(ctx, t, db, r, r.Table()); got != before {
				t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
			}
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildStopsAtAMutationFailingBeforeTheSwap leaves a delete
// failing on the live table once the backfill is done. Waiting on the live
// table's deletes before the swap, the rebuild stops at it at once, rather than
// at its bound, drops its copy, and readers keep the live table.
func TestIntegration_RebuildStopsAtAMutationFailingBeforeTheSwap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			before := perKey(ctx, t, db, r, r.Table())
			t.Cleanup(func() { killMutations(context.Background(), db, r.Table()) })
			rollup30m.SetDeleteWait(t, time.Minute)
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 5 {
					return failingDelete(ctx, db, r.Table())
				}
				return nil
			})

			err := r.Rebuild(ctx, db, noWait)
			if !errors.Is(err, rollup30m.ErrMutationFailing) || errors.Is(err, rollup30m.ErrSwapped) {
				t.Fatalf("Rebuild = %v, want it stopped at the failing mutation before the swap", err)
			}
			if got := perKey(ctx, t, db, r, r.Table()); got != before {
				t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
			}
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildStopsWhereTheLiveTableDeletesTooLong queues a cut on
// the live table once the backfill is done and holds it unfinished, as a
// mutation stuck behind a long one is. The rebuild waits for it before the
// swap, at most its bound, then stops, naming it, drops its copy, and readers
// keep the live table.
func TestIntegration_RebuildStopsWhereTheLiveTableDeletesTooLong(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedFloors(ctx, t, ch.Conn)
			before := perKey(ctx, t, db, r, r.Table())
			stopMerges(ctx, t, db, r.Table())
			rollup30m.SetDeleteWait(t, 2*time.Second)
			rollup30m.SetAfterStep(t, func(n int) error {
				if n == 5 {
					return deletes(ctx, db, false, cutRollup(r.Table()))
				}
				return nil
			})

			err := r.Rebuild(ctx, db, noWait)
			if !errors.Is(err, rollup30m.ErrMutationsUnfinished) || errors.Is(err, rollup30m.ErrSwapped) {
				t.Fatalf("Rebuild = %v, want it stopped waiting on the cut before the swap", err)
			}
			for _, want := range []string{"mutation_", "DELETE WHERE", "parts to do", "2s"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error doesn't name %q: %v", want, err)
				}
			}
			if got := perKey(ctx, t, db, r, r.Table()); got != before {
				t.Errorf("readers see a changed table:\n got %s\nwant %s", got, before)
			}
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_RebuildSwappedThenStoppedCatchingUp queues a cut on the live
// table once the copy is floored and holds it unfinished: the swap carries it
// to the old table, whose merges stay stopped, since ClickHouse stops them on
// a table, not a name. Catching up, the rebuild waits for it at most its
// bound, then stops with the copy live, says so (ErrSwapped), logs it as an
// error, and drops the old table and the copy's view.
func TestIntegration_RebuildSwappedThenStoppedCatchingUp(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedFloors(ctx, t, ch.Conn)
			logs := captureLogs(t)
			t.Cleanup(func() {
				bg := context.Background()
				for _, table := range []string{r.Table(), r.Table() + "_next"} {
					_, _ = db.ExecContext(bg, "SYSTEM START MERGES "+table)
					killMutations(bg, db, table)
				}
			})
			rollup30m.SetDeleteWait(t, 2*time.Second)
			rollup30m.SetAfterStep(t, func(n int) error {
				if n != 6 {
					return nil
				}
				if _, err := db.ExecContext(ctx, "SYSTEM STOP MERGES "+r.Table()); err != nil {
					return err
				}
				return deletes(ctx, db, false, cutRollup(r.Table()))
			})

			err := r.Rebuild(ctx, db, noWait)
			if !errors.Is(err, rollup30m.ErrSwapped) || !errors.Is(err, rollup30m.ErrMutationsUnfinished) {
				t.Fatalf("Rebuild = %v, want it stopped catching up, with the copy live", err)
			}
			logged := false
			for line := range strings.Lines(logs.String()) {
				logged = logged || strings.Contains(line, "level=ERROR") && strings.Contains(line, "swapped its copy in, then stopped")
			}
			if !logged {
				t.Errorf("the rebuild didn't log its stop as an error:\n%s", logs)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}
