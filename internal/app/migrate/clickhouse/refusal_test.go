package clickhouse_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"testing"

	"github.com/rs/xid"

	migrateclickhouse "github.com/pug-sh/pug/internal/app/migrate/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegration_UpRefusesBeforeApplyingAnything pins where pug migrate checks
// the server's version: before it applies anything, on a database already at
// the newest migration as on an empty one. A ClickHouse rolled back after 023
// has no migration pending, so a check inside a migration would never run.
// Going down checks nothing: on a server the check refuses, it is the way back.
// The version check itself is swapped for a refusal here; TestCheckVersion and
// TestOldServerRefused cover what it refuses.
func TestIntegration_UpRefusesBeforeApplyingAnything(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	name := "refusal_" + xid.New().String()
	if err := ch.Conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if err := ch.Conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" SYNC"); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})
	u, err := url.Parse(ch.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	db, err := sql.Open("clickhouse", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Setenv("CLICKHOUSE_URL", dsn)
	t.Chdir(repoRoot(t))

	tables := func(t *testing.T) uint64 {
		t.Helper()
		var n uint64
		if err := db.QueryRowContext(ctx, "SELECT count() FROM system.tables WHERE database = currentDatabase()").Scan(&n); err != nil {
			t.Fatalf("count tables: %v", err)
		}
		return n
	}
	refuse := func(t *testing.T) error {
		refusal := errors.New("refused for the test")
		migrateclickhouse.SetCheckVersionForTest(t, func(context.Context, string) error { return refusal })
		return refusal
	}

	t.Run("empty database", func(t *testing.T) {
		refusal := refuse(t)
		if err := migrateclickhouse.Up(ctx, 0); !errors.Is(err, refusal) {
			t.Fatalf("Up(0) = %v, want the refusal", err)
		}
		if err := migrateclickhouse.Up(ctx, 1); !errors.Is(err, refusal) {
			t.Fatalf("Up(1) = %v, want the refusal", err)
		}
		if n := tables(t); n != 0 {
			t.Errorf("Up created %d tables though the check refused, want none", n)
		}
	})

	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up(0) with the real check: %v", err)
	}
	t.Run("nothing pending", func(t *testing.T) {
		refusal := refuse(t)
		if err := migrateclickhouse.Up(ctx, 0); !errors.Is(err, refusal) {
			t.Fatalf("Up(0) with every migration applied = %v, want the refusal", err)
		}
	})
	t.Run("going down", func(t *testing.T) {
		newest := func() int64 {
			t.Helper()
			var v int64
			if err := db.QueryRowContext(ctx, "SELECT max(version_id) FROM goose_db_version").Scan(&v); err != nil {
				t.Fatalf("read the newest applied migration: %v", err)
			}
			return v
		}
		before := newest()
		_ = refuse(t)
		if err := migrateclickhouse.Down(ctx, 1); err != nil {
			t.Fatalf("Down(1) on a server the check refuses: %v", err)
		}
		if after := newest(); after >= before {
			t.Errorf("the newest applied migration is %d after Down(1), want one below %d", after, before)
		}
	})
}
