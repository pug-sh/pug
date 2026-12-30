package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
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
		msg   string // the record's message
		want  string // what its error says
	}{
		{found: false},
		{found: true, msg: "erasure requests are not being carried out", want: "pug scheduler is running, or pug cron erasure scheduled"},
		// A read that failed says the check didn't run, so nobody chases a stall that isn't there.
		{err: errors.New("db down"), msg: "failed to check for stalled erasure requests", want: "db down"},
	} {
		logs.Reset()
		warnStalledErasures(t.Context(), func(context.Context) (bool, error) { return tc.found, tc.err })
		got := logs.String()
		records := strings.Count(got, "\n")
		if tc.want == "" && records != 0 {
			t.Errorf("found %t, err %v: logs = %q, want none", tc.found, tc.err, got)
		}
		if tc.want != "" && (records != 1 || !strings.Contains(got, "msg="+strconv.Quote(tc.msg)) ||
			!strings.Contains(got, tc.want) || !strings.Contains(got, "level=ERROR")) {
			t.Errorf("found %t, err %v: logs = %q, want one error %q naming %q", tc.found, tc.err, got, tc.msg, tc.want)
		}
	}
}
