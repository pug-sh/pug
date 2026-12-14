package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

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
