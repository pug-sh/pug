package main

import (
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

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
}
