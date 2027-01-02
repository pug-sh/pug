package main

import (
	"slices"
	"testing"
	"time"
)

func TestRestoreOptions(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ten := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		args         []string
		batches      []uint64
		since, until time.Time
		dryRun, ok   bool
	}{
		{args: nil, ok: true},
		{args: []string{"--dry-run"}, dryRun: true, ok: true},
		{args: []string{"48211", "48212"}, batches: []uint64{48211, 48212}, ok: true},
		{args: []string{"--since", "2026-12-30T10:00:00Z"}, since: ten, ok: true},
		{args: []string{"--since", "2026-12-30T15:30:00+05:30", "--until", "1h"}, since: ten, until: now.Add(-time.Hour), ok: true},
		{args: []string{"--since", "2h"}, since: ten, ok: true},

		{args: []string{"48,211"}},
		{args: []string{"0"}},
		{args: []string{"--since", "2h", "48211"}},
		{args: []string{"--since", ""}},
		{args: []string{"--since", "-2h"}},
		{args: []string{"--since", "yesterday"}},
		{args: []string{"--until", "1h"}},
		{args: []string{"--since", "1h", "--until", "2h"}},
	} {
		cmd, _, err := newEventsCmd().Find([]string{"restore"})
		if err != nil {
			t.Fatalf("find restore: %v", err)
		}
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatalf("parse %q: %v", tc.args, err)
		}
		got, err := restoreOptions(cmd, cmd.Flags().Args(), now)
		if !tc.ok {
			if err == nil {
				t.Errorf("%q: got %+v, want an error", tc.args, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got.Batches, tc.batches) || !got.Since.Equal(tc.since) || !got.Until.Equal(tc.until) || got.DryRun != tc.dryRun {
			t.Errorf("%q: got %+v, %v", tc.args, got, err)
		}
	}
}
