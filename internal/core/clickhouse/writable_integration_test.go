package clickhouse_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	missingColumn   = 16
	readonly        = 164
	tableIsReadOnly = 242
	notEnoughSpace  = 243
)

func refusedWith(code int32) error {
	return fmt.Errorf("insert: %w", &clickhouse.Exception{Code: code})
}

func open(t *testing.T, dsn string, change func(*clickhouse.Options)) driver.Conn {
	t.Helper()
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	change(opts)
	conn, err := clickhouse.Open(opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestCheckWritable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_ = l.Close()
	gone := open(t, tc.URL, func(o *clickhouse.Options) { o.Addr = []string{l.Addr().String()} })
	// Refuses the room query, as it would a user who may not read the system tables.
	mute := open(t, tc.URL, func(o *clickhouse.Options) { o.Settings["max_subquery_depth"] = 1 })

	for name, tt := range map[string]struct {
		conn     driver.Conn
		failed   error
		wantDown bool
	}{
		"up, and a write timed out":           {tc.Conn, errors.New("i/o timeout"), false},
		"up, and a column is missing":         {tc.Conn, refusedWith(missingColumn), false},
		"up, and there is room":               {tc.Conn, refusedWith(notEnoughSpace), false},
		"up, and no table is read-only":       {tc.Conn, refusedWith(tableIsReadOnly), false},
		"up, and the user may write":          {tc.Conn, refusedWith(readonly), false},
		"up, and can't say what room is left": {mute, refusedWith(notEnoughSpace), false},
		"gone, and a write timed out":         {gone, errors.New("i/o timeout"), true},
		"gone since its disk was full":        {gone, refusedWith(notEnoughSpace), true},
		"gone since a column was missing":     {gone, refusedWith(missingColumn), true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := chq.CheckWritable(t.Context(), tt.conn, tt.failed); (err != nil) != tt.wantDown {
				t.Errorf("CheckWritable = %v, want an error: %t", err, tt.wantDown)
			}
		})
	}
}

// A connection keeps the settings it was opened with, so the check must not leave a read-only
// one in the pool for the next check and the next write.
func TestCheckWritableDropsAReadOnlyConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	for _, mode := range []string{"1", "2"} { // 1 refuses the query over its deadline's setting, 2 runs it
		t.Run("readonly "+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn := open(t, tc.URL, func(o *clickhouse.Options) { o.MaxOpenConns, o.MaxIdleConns = 1, 1 })
			if err := conn.Exec(ctx, "SET readonly = "+mode); err != nil {
				t.Fatalf("set readonly: %v", err)
			}
			if err := chq.CheckWritable(ctx, conn, refusedWith(readonly)); err == nil {
				t.Error("CheckWritable = nil on a read-only connection, want an error")
			}
			if err := chq.CheckWritable(ctx, conn, refusedWith(readonly)); err != nil {
				t.Errorf("CheckWritable = %v once the user may write, want nil", err)
			}
		})
	}
}

// The room query finds the disk pug's tables are on, so it can tell a full one.
func TestRoomQueryFailsOnAFullDisk(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	query, args, err := chq.WritableQuery(notEnoughSpace).Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	full := strings.Replace(query, "134217728", "18446744073709551615", 1)
	if full == query {
		t.Fatalf("no threshold in %s", query)
	}
	var zero uint8
	err = tc.Conn.QueryRow(t.Context(), full, args...).Scan(&zero)
	if err == nil || !strings.Contains(err.Error(), "under 128 MiB of disk left") {
		t.Errorf("room query = %v, want it to say that the disk is full", err)
	}
}
