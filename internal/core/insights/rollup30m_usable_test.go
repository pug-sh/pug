package insights

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// builtConn answers Rollup30mBuilt's query.
type builtConn struct {
	driver.Conn
	built   uint64
	err     error
	checked bool
}

func (c *builtConn) QueryRow(context.Context, string, ...any) driver.Row {
	c.checked = true
	return builtRow{conn: c}
}

type builtRow struct {
	driver.Row
	conn *builtConn
}

func (r builtRow) Scan(dest ...any) error {
	*dest[0].(*uint64) = r.conn.built
	return r.conn.err
}

func TestRollup30mUsable(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		name    string
		enabled bool
		built   uint64
		err     error
		want    bool
		log     string
	}{
		{name: "off", built: 1},
		{name: "built", enabled: true, built: 1, want: true},
		{name: "not built", enabled: true, log: "pug migrate builds it"},
		{name: "check failed", enabled: true, err: errors.New("clickhouse down"), log: "clickhouse down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			conn := &builtConn{built: tc.built, err: tc.err}
			if got := Rollup30mUsable(t.Context(), conn, Config{Rollup30mEnabled: tc.enabled}); got != tc.want {
				t.Errorf("Rollup30mUsable = %t, want %t", got, tc.want)
			}
			if conn.checked != tc.enabled {
				t.Errorf("checked ClickHouse = %t, want %t", conn.checked, tc.enabled)
			}
			if out := logs.String(); (tc.log == "") != (out == "") || !strings.Contains(out, tc.log) {
				t.Errorf("logs = %q, want %q", out, tc.log)
			}
		})
	}
}
