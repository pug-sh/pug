package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestWarnStalledErasures(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		found bool
		err   error
		want  string
	}{
		{found: false},
		{found: true, want: "pug cron erasure is scheduled and succeeding"},
		{err: errors.New("db down"), want: "db down"},
	} {
		logs.Reset()
		warnStalledErasures(t.Context(), func(context.Context) (bool, error) { return tc.found, tc.err })
		got := logs.String()
		records := strings.Count(got, "\n")
		if tc.want == "" && records != 0 {
			t.Errorf("found %t, err %v: logs = %q, want none", tc.found, tc.err, got)
		}
		if tc.want != "" && (records != 1 || !strings.Contains(got, tc.want) || !strings.Contains(got, "level=ERROR")) {
			t.Errorf("found %t, err %v: logs = %q, want one error naming %q", tc.found, tc.err, got, tc.want)
		}
	}
}
