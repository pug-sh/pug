package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// TestUsableRollups pins which start check feeds which rollup: each is on only
// when its own view is built, and the warning names the one that isn't.
func TestUsableRollups(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		built           *rollup30m.Rollup
		events, numeric bool
		unbuilt         string
	}{
		{rollup30m.Events, true, false, "the 30-minute numeric rollup"},
		{rollup30m.Numeric, false, true, "the 30-minute event rollup"},
	} {
		t.Run(tc.built.Table(), func(t *testing.T) {
			logs.Reset()
			events, numeric := usableRollups(t.Context(), true, func(_ context.Context, r *rollup30m.Rollup) (bool, error) {
				return r == tc.built, nil
			})
			if events != tc.events || numeric != tc.numeric {
				t.Errorf("usableRollups = %t, %t, want %t, %t", events, numeric, tc.events, tc.numeric)
			}
			if out := logs.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, `rollup="`+tc.unbuilt+`"`) {
				t.Errorf("logs = %q, want one warning naming %s", out, tc.unbuilt)
			}
		})
	}
}

func TestRollupUsable(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, name := range []string{"the 30-minute event rollup", "the 30-minute numeric rollup"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				enabled bool
				built   bool
				err     error
				want    bool
				log     string
			}{
				{name: "off", built: true},
				{name: "built", enabled: true, built: true, want: true},
				{name: "not built", enabled: true, log: "pug migrate builds it"},
				{name: "check failed", enabled: true, err: errors.New("clickhouse down"), log: "clickhouse down"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					logs.Reset()
					checked := false
					got := rollupUsable(t.Context(), tc.enabled, name, func(context.Context) (bool, error) {
						checked = true
						return tc.built, tc.err
					})
					if got != tc.want {
						t.Errorf("rollupUsable = %t, want %t", got, tc.want)
					}
					if checked != tc.enabled {
						t.Errorf("checked ClickHouse = %t, want %t", checked, tc.enabled)
					}
					out := logs.String()
					if (tc.log == "") != (out == "") || !strings.Contains(out, tc.log) {
						t.Errorf("logs = %q, want %q", out, tc.log)
					}
					// Both rollups log the same message, so only this tells them apart.
					if out != "" && !strings.Contains(out, `rollup="`+name+`"`) {
						t.Errorf("logs = %q, want them to name %s", out, name)
					}
				})
			}
		})
	}
}
