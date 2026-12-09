package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRollup30mUsable(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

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
		{name: "not built", enabled: true, log: "pug clickhouse rebuild-rollup"},
		{name: "check failed", enabled: true, err: errors.New("clickhouse down"), log: "clickhouse down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			checked := false
			got := rollup30mUsable(t.Context(), tc.enabled, func(context.Context) (bool, error) {
				checked = true
				return tc.built, tc.err
			})
			if got != tc.want {
				t.Errorf("rollup30mUsable = %t, want %t", got, tc.want)
			}
			if checked != tc.enabled {
				t.Errorf("checked ClickHouse = %t, want %t", checked, tc.enabled)
			}
			if out := logs.String(); (tc.log == "") != (out == "") || !strings.Contains(out, tc.log) {
				t.Errorf("logs = %q, want %q", out, tc.log)
			}
		})
	}
}
