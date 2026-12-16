package rollup30m_test

import (
	"context"
	sqldriver "database/sql/driver"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegration_ProfileReadsTheUsersSettings reads the profile of the test
// server's user, which caps and fixes nothing, through the query a run sends,
// and then of a session with readonly = 1, in which the user can change no
// setting, so each reads as fixed to its default.
func TestIntegration_ProfileReadsTheUsersSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	got, err := rollup30m.ReadProfile(ctx, open(t, ch))
	if err != nil {
		t.Fatalf("ReadProfile: %v", err)
	}
	if want := (rollup30m.Profile{}); !reflect.DeepEqual(got, want) {
		t.Errorf("ReadProfile = %+v, want %+v", got, want)
	}

	got, err = rollup30m.ReadProfile(ctx, openWith(t, ch, "readonly", "1"))
	if err != nil {
		t.Fatalf("ReadProfile with readonly = 1: %v", err)
	}
	fixed := map[string]string{
		"apply_mutations_on_fly": "0", "use_query_condition_cache": "1", "max_bytes_before_external_group_by": "0", "optimize_on_insert": "1",
	}
	for _, mode := range []string{
		"read_overflow_mode", "read_overflow_mode_leaf", "group_by_overflow_mode", "sort_overflow_mode",
		"result_overflow_mode", "timeout_overflow_mode", "timeout_overflow_mode_leaf", "set_overflow_mode",
		"join_overflow_mode", "transfer_overflow_mode", "distinct_overflow_mode",
	} {
		fixed[mode] = "throw"
	}
	if want := (rollup30m.Profile{TimeFixed: true, Fixed: fixed}); !reflect.DeepEqual(got, want) {
		t.Errorf("ReadProfile with readonly = 1 = %+v, want %+v", got, want)
	}
}

// TestIntegration_ARunRefusesWhatItsProfileForbids makes a build and a rebuild
// read profiles that would refuse their statements: one capping
// max_execution_time under the time asked for, or so low that no month has
// time, one whose minimum is over the time asked for, or over what its cap
// allows, one that doesn't let the user set the time asked for, ones that fix an
// overflow mode to another than throw, under which a read that reached a limit
// would return part of its answer and succeed, ones that fix
// apply_mutations_on_fly either way, one that fixes the query condition cache
// on, ones that fix the size a GROUP BY spills at to another than half the
// memory cap, and one that fixes the merge on insert on. Each refuses before it
// changes anything.
func TestIntegration_ARunRefusesWhatItsProfileForbids(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			before := perKey(ctx, t, db, r, r.Table())
			for _, c := range []struct {
				name    string
				profile rollup30m.Profile
				asked   time.Duration
				want    string
			}{
				{"a time over the cap", rollup30m.Profile{Capped: true, TimeCap: 10 * time.Minute}, time.Hour, "at most 9m54s"},
				{"a cap that leaves no time", rollup30m.Profile{Capped: true, TimeCap: 5 * time.Second}, 0, "raise the cap"},
				{"a time under the minimum", rollup30m.Profile{Capped: true, TimeCap: 10 * time.Minute, Floored: true, TimeMin: time.Minute}, 10 * time.Second, "at least 1m0s"},
				{"a minimum over what the cap allows", rollup30m.Profile{Capped: true, TimeCap: 10 * time.Minute, Floored: true, TimeMin: 595 * time.Second}, 0, "lower the minimum"},
				{"a time the user can't set", rollup30m.Profile{TimeFixed: true}, time.Hour, "drop the flag"},
				{"break, fixed", rollup30m.Profile{Fixed: map[string]string{"timeout_overflow_mode": "break"}}, 0, "timeout_overflow_mode"},
				{"any, fixed on a GROUP BY", rollup30m.Profile{Fixed: map[string]string{"group_by_overflow_mode": "any"}}, 0, "group_by_overflow_mode"},
				{"deletes on the fly, fixed off", rollup30m.Profile{Fixed: map[string]string{"apply_mutations_on_fly": "0"}}, 0, "apply_mutations_on_fly"},
				{"deletes on the fly, fixed on", rollup30m.Profile{Fixed: map[string]string{"apply_mutations_on_fly": "1"}}, 0, "apply_mutations_on_fly"},
				{"the condition cache, fixed on", rollup30m.Profile{Fixed: map[string]string{"use_query_condition_cache": "1"}}, 0, "use_query_condition_cache"},
				{"no spill, fixed", rollup30m.Profile{Fixed: map[string]string{"max_bytes_before_external_group_by": "0"}}, 0, "max_bytes_before_external_group_by"},
				{"a spill at another size, fixed", rollup30m.Profile{Fixed: map[string]string{"max_bytes_before_external_group_by": "1073741824"}}, 0, "--max-memory-usage 2147483648"},
				{"the merge on insert, fixed on", rollup30m.Profile{Fixed: map[string]string{"optimize_on_insert": "1"}}, 0, "optimize_on_insert"},
			} {
				t.Run(c.name, func(t *testing.T) {
					rollup30m.SetProfile(t, c.profile)
					for _, run := range []struct {
						name string
						run  func() error
					}{
						{"build", func() error {
							return r.Build(ctx, db, rollup30m.Options{Truncate: true, MaxExecutionTime: c.asked, Wait: noWait.Wait})
						}},
						{"rebuild", func() error {
							return r.Rebuild(ctx, db, rollup30m.Options{MaxExecutionTime: c.asked, Wait: noWait.Wait})
						}},
					} {
						if err := run.run(); err == nil || !strings.Contains(err.Error(), c.want) {
							t.Errorf("%s = %v, want a refusal naming %q", run.name, err, c.want)
						}
					}
					mustBuilt(ctx, t, db, r, true)
					if got := perKey(ctx, t, db, r, r.Table()); got != before {
						t.Errorf("the refused runs changed the rollup:\n got %s\nwant %s", got, before)
					}
					noLeftovers(ctx, t, db, r)
				})
			}
		})
	}
}

// TestIntegration_ARunTakesAProfileFixedToItsSettings makes a build and a
// rebuild read a profile that fixes every setting they send to the value they
// send: each overflow mode to throw, the query condition cache off, the size a
// GROUP BY spills at to half the default memory cap, and the merge on insert
// off. Both run.
func TestIntegration_ARunTakesAProfileFixedToItsSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			fixed := map[string]string{
				"use_query_condition_cache":          "0",
				"max_bytes_before_external_group_by": strconv.FormatUint(rollup30m.DefaultMaxMemory/2, 10),
				"optimize_on_insert":                 "0",
			}
			for _, mode := range []string{
				"read_overflow_mode", "read_overflow_mode_leaf", "group_by_overflow_mode", "sort_overflow_mode",
				"result_overflow_mode", "timeout_overflow_mode", "timeout_overflow_mode_leaf", "set_overflow_mode",
				"join_overflow_mode", "transfer_overflow_mode", "distinct_overflow_mode",
			} {
				fixed[mode] = "throw"
			}
			rollup30m.SetProfile(t, rollup30m.Profile{Fixed: fixed})
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_AFixedTimeLimitRunsPastTheReadTimeout makes a build read a
// profile that fixes max_execution_time at 20 seconds. A month then runs under
// a deadline that clickhouse-go sends on as max_execution_time = 20, the one
// value the profile takes, so the connection's read timeout of 1 second doesn't
// cut the month short: it takes 3 seconds and finishes.
func TestIntegration_AFixedTimeLimitRunsPastTheReadTimeout(t *testing.T) {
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
		rollup30m.SetProfile(t, rollup30m.Profile{TimeFixed: true, TimeFixedAt: 20 * time.Second})

		run := openURL(t, ch.URL, url.Values{"read_timeout": {"1s"}, "log_comment": {"fixed-run"}})
		if err := r.Build(ctx, run, noWait); err != nil {
			t.Fatalf("Build = %v, want the month to outlive the read timeout", err)
		}
		mustBuilt(ctx, t, db, r, true)
		if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
			t.Fatalf("flush logs: %v", err)
		}
		var sent []string
		if err := db.QueryRowContext(ctx, "SELECT groupArray(Settings['max_execution_time']) FROM system.query_log"+
			" WHERE current_database = currentDatabase() AND log_comment = 'fixed-run' AND type = 'QueryStart'"+
			" AND startsWith(query, 'INSERT INTO "+r.Table()+" (')").Scan(&sent); err != nil {
			t.Fatalf("read the month's INSERT: %v", err)
		}
		if len(sent) == 0 || slices.ContainsFunc(sent, func(v string) bool { return v != "20" }) {
			t.Errorf("the months' INSERTs sent max_execution_time %q, want 20 for each, the profile's", sent)
		}
	})
}

// TestIntegration_AFixedTimeLimitPastItsDeadlineNamesTheProfile makes a build
// read a profile that fixes max_execution_time at 7 seconds, which leaves a
// month a deadline of 2.999 seconds, and a month that takes 6. The build fails
// with an error that names the profile's time limit, not --max-execution-time,
// which the profile doesn't let the run send.
func TestIntegration_AFixedTimeLimitPastItsDeadlineNamesTheProfile(t *testing.T) {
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
		slowInserts(ctx, t, db, r, 6)
		rollup30m.SetProfile(t, rollup30m.Profile{TimeFixed: true, TimeFixedAt: 7 * time.Second})

		err := r.Build(ctx, db, noWait)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Build = %v, want the month's deadline exceeded", err)
		}
		for _, want := range []string{"2026-11", "7s", "doesn't let the user change it"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error doesn't name %s: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "--max-execution-time") {
			t.Errorf("the error names --max-execution-time, which the profile refuses: %v", err)
		}
	})
}

// TestIntegration_AFixedTimeLimitLeavesTheReadTimeout makes a build read a
// profile that fixes max_execution_time at 0, no limit, which no deadline can
// match: clickhouse-go sends a deadline on as max_execution_time, its seconds
// left plus 5. A month then runs under no deadline of its own, so the URL's
// read timeout bounds it, and a month that outlives it fails the build with an
// error that says to raise read_timeout.
func TestIntegration_AFixedTimeLimitLeavesTheReadTimeout(t *testing.T) {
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
		rollup30m.SetProfile(t, rollup30m.Profile{TimeFixed: true})

		err := r.Build(ctx, openWith(t, ch, "read_timeout", "1s"), noWait)
		if !errors.Is(err, sqldriver.ErrBadConn) {
			t.Fatalf("Build = %v, want the month's connection broken at the read timeout", err)
		}
		for _, want := range []string{"2026-11", "read_timeout"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error doesn't name %s: %v", want, err)
			}
		}
		if n := tablesNamed(ctx, t, db, r.Table()+"_build_lock"); n != 0 {
			t.Error("the build left its lock")
		}
	})
}
