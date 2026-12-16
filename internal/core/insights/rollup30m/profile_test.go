package rollup30m_test

import (
	"context"
	sqldriver "database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegration_ProfileReadsTheUsersSettings reads the profile of the test
// server's user, which caps and fixes nothing, through the query a run sends.
func TestIntegration_ProfileReadsTheUsersSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	got, err := rollup30m.ReadProfile(context.Background(), open(t, ch))
	if err != nil {
		t.Fatalf("ReadProfile: %v", err)
	}
	if want := (rollup30m.Profile{Overflow: "throw"}); got != want {
		t.Errorf("ReadProfile = %+v, want %+v", got, want)
	}
}

// TestIntegration_ARunRefusesWhatItsProfileForbids makes a build and a rebuild
// read profiles that would refuse a month's INSERT: one capping
// max_execution_time under the time asked for, or so low that no month has
// time, one that doesn't let the user set the time asked for, and one that
// fixes timeout_overflow_mode to 'break', under which a month that reached its
// limit would insert part of its rows and succeed. Each refuses before it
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
				{"a time over the cap", rollup30m.Profile{Capped: true, TimeCap: 10 * time.Minute, Overflow: "throw"}, time.Hour, "at most 9m54s"},
				{"a cap that leaves no time", rollup30m.Profile{Capped: true, TimeCap: 5 * time.Second, Overflow: "throw"}, 0, "raise the cap"},
				{"a time the user can't set", rollup30m.Profile{TimeFixed: true, Overflow: "throw"}, time.Hour, "drop the flag"},
				{"break, fixed", rollup30m.Profile{OverflowFixed: true, Overflow: "break"}, 0, "timeout_overflow_mode"},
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

// TestIntegration_AFixedTimeLimitLeavesTheReadTimeout makes a build read a
// profile that doesn't let the user change max_execution_time. A month then
// runs under no deadline of its own, which clickhouse-go would send on as
// max_execution_time, so the URL's read timeout bounds it, and a month that
// outlives it fails the build with an error that says to raise read_timeout.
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
		rollup30m.SetProfile(t, rollup30m.Profile{TimeFixed: true, Overflow: "throw"})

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
