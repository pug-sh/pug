package main

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// TestRebuildTarget checks the rollup each --rollup names, and whether its
// rebuild swaps a copy in or, with --truncate, builds in place.
func TestRebuildTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		truncate bool
		want     *rollup30m.Rollup
		swap     bool
	}{
		// Either rollup swaps a copy in, unless --truncate asks for a rebuild in place.
		{"events", false, rollup30m.Events, true},
		{"events", true, rollup30m.Events, false},
		{"numeric", false, rollup30m.Numeric, true},
		{"numeric", true, rollup30m.Numeric, false},
	} {
		r, swap, err := rebuildTarget(tc.name, tc.truncate)
		if err != nil {
			t.Errorf("rebuildTarget(%q, %t): %v", tc.name, tc.truncate, err)
			continue
		}
		if r != tc.want || swap != tc.swap {
			t.Errorf("rebuildTarget(%q, %t) = %s, swap %t; want %s, swap %t",
				tc.name, tc.truncate, r.Table(), swap, tc.want.Table(), tc.swap)
		}
	}

	r, swap, err := rebuildTarget("counts", false)
	if err == nil || r != nil || swap {
		t.Fatalf("rebuildTarget(%q, false) = %v, swap %t, err %v; want only an error", "counts", r, swap, err)
	}
	for _, name := range []string{"events", "numeric"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error doesn't name %s: %v", name, err)
		}
	}
}

// TestRebuildRollupDefault pins what rebuild-rollup without --rollup rebuilds:
// the event rollup, as it did before the flag existed.
func TestRebuildRollupDefault(t *testing.T) {
	f := newRebuildRollupCmd().Flags().Lookup("rollup")
	if f == nil {
		t.Fatal("rebuild-rollup has no --rollup flag")
	}
	r, _, err := rebuildTarget(f.DefValue, false)
	if err != nil || r != rollup30m.Events {
		t.Errorf("--rollup defaults to %q (err %v), want one naming the event rollup", f.DefValue, err)
	}
}

// TestRebuildRollupMaxExecutionTime pins --max-execution-time: a time limit for
// each month, an hour unless set.
func TestRebuildRollupMaxExecutionTime(t *testing.T) {
	f := newRebuildRollupCmd().Flags().Lookup("max-execution-time")
	if f == nil {
		t.Fatal("rebuild-rollup has no --max-execution-time flag")
	}
	if f.DefValue != rollup30m.DefaultMaxExecutionTime.String() {
		t.Errorf("--max-execution-time defaults to %s, want %s", f.DefValue, rollup30m.DefaultMaxExecutionTime)
	}
	if !strings.Contains(f.Usage, "each month") {
		t.Errorf("--max-execution-time's help %q doesn't say the limit is for each month", f.Usage)
	}
	if !strings.Contains(f.Usage, "not unlimited") {
		t.Errorf("--max-execution-time's help %q doesn't say 0 is the default, not ClickHouse's unlimited", f.Usage)
	}
	for _, c := range []struct {
		args []string
		want time.Duration
	}{
		{nil, 0},
		{[]string{"--max-execution-time", "90m"}, 90 * time.Minute},
		{[]string{"--max-execution-time", "1h"}, time.Hour},
	} {
		cmd := newRebuildRollupCmd()
		if err := cmd.ParseFlags(c.args); err != nil {
			t.Fatalf("parse %q: %v", c.args, err)
		}
		if got := maxExecutionTime(cmd); got != c.want {
			t.Errorf("maxExecutionTime after %q = %s, want %s: an hour given is passed on, to be refused over a profile's cap", c.args, got, c.want)
		}
	}
}

// TestIntegration_RebuildRollupOutlivesItsURLsConnectionLifetime rebuilds over a
// URL whose connections expire after a millisecond. A rebuild holds one
// connection throughout, and clickhouse-go's expire an hour after they open
// unless the URL says otherwise, which a long rebuild outlasts.
func TestIntegration_RebuildRollupOutlivesItsURLsConnectionLifetime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	u, err := url.Parse(testutil.SetupClickHouse(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("conn_max_lifetime", "1ms")
	u.RawQuery = q.Encode()
	t.Setenv("CLICKHOUSE_URL", u.String())
	logger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(logger) })

	// Over an empty events table a build waits for no cutover.
	cmd := newRebuildRollupCmd()
	cmd.SetArgs([]string{"--truncate"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rebuild-rollup --truncate: %v", err)
	}
}
