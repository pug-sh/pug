package main

import (
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/app/rolluprepair"
)

func TestRepairRollupsOptions(t *testing.T) {
	december9 := time.Date(2026, time.December, 9, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		args []string
		want rolluprepair.Options
		err  string
	}{
		{nil, rolluprepair.Options{}, ""},
		{[]string{"--project", "p1", "--event", "purchase", "--apply"}, rolluprepair.Options{ProjectID: "p1", Kind: "purchase", Apply: true}, ""},
		{[]string{"--from", "2026-12-09"}, rolluprepair.Options{From: december9}, ""},
		{[]string{"--from", "2026-12-09", "--to", "2026-12-09"}, rolluprepair.Options{From: december9, To: december9}, ""},
		{[]string{"--from", "2026-12-10", "--to", "2026-12-09"}, rolluprepair.Options{}, "--from is after --to"},
		{[]string{"--to", "9 December"}, rolluprepair.Options{}, `--to must be a YYYY-MM-DD date, got "9 December"`},
		// A script whose variable is empty must not repair every project.
		{[]string{"--project", ""}, rolluprepair.Options{}, "--project must not be empty"},
		{[]string{"--event", ""}, rolluprepair.Options{}, "--event must not be empty"},
		{[]string{"--from", ""}, rolluprepair.Options{}, `--from must be a YYYY-MM-DD date, got ""`},
		// Go's zero time means no limit, and the limit of --to is the day after it.
		{[]string{"--from", "0001-01-01"}, rolluprepair.Options{}, `--from must be a YYYY-MM-DD date, got "0001-01-01"`},
		{[]string{"--to", "0001-01-01", "--apply"}, rolluprepair.Options{}, `--to must be a YYYY-MM-DD date, got "0001-01-01"`},
		{[]string{"--to", "0000-12-31", "--apply"}, rolluprepair.Options{}, `--to must be a YYYY-MM-DD date, got "0000-12-31"`},
	} {
		cmd := newRepairRollupsCmd()
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatalf("parse %q: %v", tc.args, err)
		}
		got, err := repairOptions(cmd)
		if message := errorText(err); got != tc.want || message != tc.err {
			t.Errorf("%q: %+v, %q, want %+v, %q", tc.args, got, message, tc.want, tc.err)
		}
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
