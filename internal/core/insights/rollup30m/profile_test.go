package rollup30m_test

import (
	"context"
	"database/sql"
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
// then of a session with readonly = 1, in which the user can change no
// setting, so each reads as fixed to its default, and then of a user whose
// profile limits some of them.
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
		"max_memory_usage": "0", "mutations_sync": "0", "max_table_size_to_drop": "50000000000",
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

	got, err = rollup30m.ReadProfile(ctx, openAs(t, ch, testutil.BoundedUser))
	if err != nil {
		t.Fatalf("ReadProfile as %s: %v", testutil.BoundedUser, err)
	}
	want := rollup30m.Profile{
		TimeDisallowed: []time.Duration{3604 * time.Second},
		Fixed:          map[string]string{"use_query_condition_cache": "1"},
		Bounds: map[string]rollup30m.Bound{
			"apply_mutations_on_fly": {Value: "1", Min: "1"},
			"max_memory_usage":       {Value: "0", Min: "1000", Max: "3000000000"},
			"read_overflow_mode":     {Value: "throw", Max: "break"},
			"group_by_overflow_mode": {Value: "any", Disallowed: []string{"throw"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadProfile as %s = %+v, want %+v", testutil.BoundedUser, got, want)
	}
}

// openAs returns a database/sql handle on ch's database as user, whose
// password is the default user's.
func openAs(t *testing.T, ch *testutil.TestClickHouse, user string) *sql.DB {
	t.Helper()
	u, err := url.Parse(ch.URL)
	if err != nil {
		t.Fatalf("parse %s: %v", ch.URL, err)
	}
	password, _ := u.User.Password()
	u.User = url.UserPassword(user, password)
	return openURL(t, u.String(), nil)
}

// TestIntegration_ARunRefusesItsUsersLimits builds and rebuilds as a user whose
// profile refuses settings the runs send: the reads' apply_mutations_on_fly
// under its minimum, the default memory cap over its maximum, a GROUP BY's
// overflow mode of throw, which it refuses, and the query condition cache off,
// which it fixes on. Each run names every one of them, and the flag to pass,
// and refuses before it changes anything. Its maximum on read_overflow_mode,
// break, refuses nothing: the runs send throw, the value it already has, which
// ClickHouse checks against no limit.
func TestIntegration_ARunRefusesItsUsersLimits(t *testing.T) {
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
			bounded := openAs(t, ch, testutil.BoundedUser)
			for _, run := range []struct {
				name string
				run  func() error
				// command is the rebuild-rollup the refusal advises, which
				// rebuilds in place where the refused run did.
				command string
			}{
				{"build", func() error {
					return r.Build(ctx, bounded, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
				}, "rebuild-rollup --rollup " + r.Flag() + " --truncate --max-memory-usage 3000000000"},
				{"rebuild", func() error { return r.Rebuild(ctx, bounded, noWait) },
					"rebuild-rollup --rollup " + r.Flag() + " --max-memory-usage 3000000000"},
			} {
				err := run.run()
				if err == nil {
					t.Fatalf("%s ran under a profile that refuses its settings", run.name)
				}
				for _, want := range []string{
					"a minimum of 1 on apply_mutations_on_fly", "a maximum of 3000000000 on max_memory_usage",
					run.command, "refuses throw for group_by_overflow_mode", "use_query_condition_cache",
				} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s = %v, want a refusal naming %q", run.name, err, want)
					}
				}
				if strings.Contains(err.Error(), "read_overflow_mode") {
					t.Errorf("%s refused read_overflow_mode, which the profile already sets to throw: %v", run.name, err)
				}
			}
			mustBuilt(ctx, t, db, r, true)
			if got := perKey(ctx, t, db, r, r.Table()); got != before {
				t.Errorf("the refused runs changed the rollup:\n got %s\nwant %s", got, before)
			}
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_ARunRefusesWhatItsProfileForbids makes a build and a rebuild
// read profiles that would refuse their statements: one capping
// max_execution_time under the time asked for, or so low that no month has
// time, one whose minimum is over the time asked for, or over what its cap
// allows, one that doesn't let the user set the time asked for, one that
// refuses the max_execution_time a month sends, ones that fix an
// overflow mode to another than throw, under which a read that reached a limit
// would return part of its answer and succeed, ones that fix
// apply_mutations_on_fly either way, one that fixes the query condition cache
// on, ones that fix the size a GROUP BY spills at to another than half the
// memory cap, one that fixes the merge on insert on, one the memory cap, and
// one the size past which ClickHouse refuses to drop a table, which a run's
// drops lift. Then ones whose limits refuse a value a run sends: a minimum over
// it, a maximum under it, a maximum under the minimum, and a list of values the
// profile refuses. Each names the setting, the limit and the value, and for
// the memory cap and the size a GROUP BY spills at, a --max-memory-usage that
// meets every limit on both, or that none does. Each refuses before it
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
				{"a time the profile refuses", rollup30m.Profile{TimeDisallowed: []time.Duration{3604 * time.Second}}, 0, "refuses 3604 for max_execution_time"},
				{"break, fixed", rollup30m.Profile{Fixed: map[string]string{"timeout_overflow_mode": "break"}}, 0, "timeout_overflow_mode"},
				{"any, fixed on a GROUP BY", rollup30m.Profile{Fixed: map[string]string{"group_by_overflow_mode": "any"}}, 0, "group_by_overflow_mode"},
				{"deletes on the fly, fixed off", rollup30m.Profile{Fixed: map[string]string{"apply_mutations_on_fly": "0"}}, 0, "apply_mutations_on_fly"},
				{"deletes on the fly, fixed on", rollup30m.Profile{Fixed: map[string]string{"apply_mutations_on_fly": "1"}}, 0, "apply_mutations_on_fly"},
				{"the condition cache, fixed on", rollup30m.Profile{Fixed: map[string]string{"use_query_condition_cache": "1"}}, 0, "use_query_condition_cache"},
				{"no spill, fixed", rollup30m.Profile{Fixed: map[string]string{"max_bytes_before_external_group_by": "0"}}, 0, "max_bytes_before_external_group_by"},
				{"a spill at another size, fixed", rollup30m.Profile{Fixed: map[string]string{"max_bytes_before_external_group_by": "1073741824"}}, 0, "--max-memory-usage 2147483649"},
				{"the merge on insert, fixed on", rollup30m.Profile{Fixed: map[string]string{"optimize_on_insert": "1"}}, 0, "optimize_on_insert"},
				{"a memory cap, fixed", rollup30m.Profile{Fixed: map[string]string{"max_memory_usage": "3000000000"}}, 0, "--max-memory-usage 3000000000"},
				{"the drop size limit, fixed", rollup30m.Profile{Fixed: map[string]string{"max_table_size_to_drop": "50000000000"}}, 0,
					"allow max_table_size_to_drop = 0 for this user: let the user set it"},
				{"the reads' deletes on the fly, under a minimum", bounds("apply_mutations_on_fly", rollup30m.Bound{Value: "1", Min: "1"}), 0, "a minimum of 1 on apply_mutations_on_fly"},
				{"the backfill's deletes on the fly, over a maximum", bounds("apply_mutations_on_fly", rollup30m.Bound{Value: "0", Max: "0"}), 0, "a maximum of 0 on apply_mutations_on_fly"},
				{"the condition cache, a maximum under its minimum", bounds("use_query_condition_cache", rollup30m.Bound{Value: "1", Min: "1", Max: "0"}), 0, "a maximum on use_query_condition_cache, 0, under its minimum, 1"},
				{"the merge on insert, under a minimum", bounds("optimize_on_insert", rollup30m.Bound{Value: "1", Min: "1"}), 0, "a minimum of 1 on optimize_on_insert"},
				{"the drop size limit, under a minimum", bounds("max_table_size_to_drop", rollup30m.Bound{Value: "50000000000", Min: "1"}), 0,
					"allow max_table_size_to_drop = 0 for this user: lower the minimum to 0, or drop it"},
				{"the drop size limit, 0 refused", bounds("max_table_size_to_drop", rollup30m.Bound{Value: "50000000000", Disallowed: []string{"0"}}), 0,
					"allow max_table_size_to_drop = 0 for this user: take 0 off the values it refuses"},
				{"throw, refused", bounds("sort_overflow_mode", rollup30m.Bound{Value: "break", Disallowed: []string{"throw"}}), 0, "refuses throw for sort_overflow_mode"},
				{"throw, over a maximum of break", bounds("set_overflow_mode", rollup30m.Bound{Value: "break", Max: "break"}), 0, "a maximum of break on set_overflow_mode"},
				{"a memory cap under the default", bounds("max_memory_usage", rollup30m.Bound{Value: "0", Max: "3000000000"}), 0, "--max-memory-usage 3000000000"},
				{"a memory minimum over the default", bounds("max_memory_usage", rollup30m.Bound{Value: "0", Min: "8589934592"}), 0, "--max-memory-usage 8589934592"},
				{"a spill cap under half the default", bounds("max_bytes_before_external_group_by", rollup30m.Bound{Value: "0", Max: "1073741824"}), 0, "--max-memory-usage 2147483649"},
				{"a spill minimum over half the default", bounds("max_bytes_before_external_group_by", rollup30m.Bound{Value: "0", Min: "4294967296"}), 0, "--max-memory-usage 8589934592"},
				{"caps on both", rollup30m.Profile{Bounds: map[string]rollup30m.Bound{
					"max_memory_usage":                   {Value: "0", Max: "3000000000"},
					"max_bytes_before_external_group_by": {Value: "0", Max: "1073741824"},
				}}, 0, "--max-memory-usage 2147483649"},
				{"limits no memory cap meets", rollup30m.Profile{Bounds: map[string]rollup30m.Bound{
					"max_memory_usage":                   {Value: "0", Max: "3000000000"},
					"max_bytes_before_external_group_by": {Value: "0", Min: "2147483648"},
				}}, 0, "no --max-memory-usage"},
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

// bounds returns a profile that limits name to b.
func bounds(name string, b rollup30m.Bound) rollup30m.Profile {
	return rollup30m.Profile{Bounds: map[string]rollup30m.Bound{name: b}}
}

// TestIntegration_ALimitOnDeletesRefusesOnlyARebuild makes a build and a
// rebuild read profiles that refuse mutations_sync = 0, which only a rebuild
// sends, with its deletes: the rebuild refuses before it changes anything,
// and the build runs.
func TestIntegration_ALimitOnDeletesRefusesOnlyARebuild(t *testing.T) {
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
			writeStaleRow(ctx, t, db, r)
			for _, c := range []struct {
				name    string
				profile rollup30m.Profile
				want    string
			}{
				{"fixed", rollup30m.Profile{Fixed: map[string]string{"mutations_sync": "2"}}, "mutations_sync"},
				{"under a minimum", bounds("mutations_sync", rollup30m.Bound{Value: "1", Min: "1"}), "a minimum of 1 on mutations_sync"},
			} {
				t.Run(c.name, func(t *testing.T) {
					rollup30m.SetProfile(t, c.profile)
					if err := r.Rebuild(ctx, db, noWait); err == nil || !strings.Contains(err.Error(), c.want) {
						t.Errorf("Rebuild = %v, want a refusal naming %q", err, c.want)
					}
					if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()+" WHERE project_id = 'proj_stale'"); n == 0 {
						t.Error("the refused rebuild swapped its copy in")
					}
					noLeftovers(ctx, t, db, r)
				})
			}
			rollup30m.SetProfile(t, rollup30m.Profile{Fixed: map[string]string{"mutations_sync": "2"}})
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build = %v, want it to run: it sends no mutations_sync", err)
			}
			matchesFreshBuild(ctx, t, db, r)
		})
	}
}

// TestIntegration_ARunTakesAProfileThatBoundsItsSettings makes a build and a
// rebuild read a profile whose limits each value they send meets: the memory
// cap and the spill at their maximums, the cap at its minimum, throw at the
// minimum of a mode set to break, deletes on the fly under its maximum, the
// merge on insert off over its minimum, and deletes queued under a maximum of
// waiting for them. Both run.
func TestIntegration_ARunTakesAProfileThatBoundsItsSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	memory := strconv.FormatUint(rollup30m.DefaultMaxMemory, 10)
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			rollup30m.SetProfile(t, rollup30m.Profile{Bounds: map[string]rollup30m.Bound{
				"max_memory_usage":                   {Value: "0", Min: memory, Max: memory},
				"max_bytes_before_external_group_by": {Value: "0", Max: strconv.FormatUint(rollup30m.DefaultMaxMemory/2, 10)},
				"read_overflow_mode":                 {Value: "break", Min: "throw"},
				"apply_mutations_on_fly":             {Value: "0", Max: "1"},
				"optimize_on_insert":                 {Value: "1", Min: "0"},
				"mutations_sync":                     {Value: "1", Max: "2"},
			}})
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			writeStaleRow(ctx, t, db, r)
			if err := r.Rebuild(ctx, db, noWait); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			matchesFreshBuild(ctx, t, db, r)
			noLeftovers(ctx, t, db, r)
		})
	}
}

// TestIntegration_ARunTakesAProfileFixedToItsSettings makes a build and a
// rebuild read a profile that fixes every setting they send to the value they
// send: each overflow mode to throw, the query condition cache off, the memory
// cap to the default, the size a GROUP BY spills at to half of it, the merge
// on insert off, and deletes queued without waiting. Both run.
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
				"max_memory_usage":                   strconv.FormatUint(rollup30m.DefaultMaxMemory, 10),
				"mutations_sync":                     "0",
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
