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
		// The event rollup is rebuilt in place until its rebuild moves to the swap.
		{"events", false, rollup30m.Events, false},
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
