package clickhouse_test

import (
	"context"
	"database/sql"
	"flag"
	"net/url"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	migrateclickhouse "github.com/pug-sh/pug/internal/app/migrate/clickhouse"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
)

var oldServer = flag.Bool("old-server", false, "run TestOldServerRefused: start a ClickHouse below pug's floor and check pug refuses it")

// oldClickHouseImage is 26.5.1.882-alpine, the build the tests ran on before
// 26.8. It has bucketed Map serialization but not the fixes pug needs, which
// the 26.5 line got in 26.5.7.64.
const oldClickHouseImage = "clickhouse/clickhouse-server@sha256:a4202d2f7a0c0ac98aca2bda670f5b7278722463c0bdd4c2de5241e8e1e898ed"

// TestOldServerRefused checks both places pug refuses a ClickHouse below the
// floor: opening a connection, which every process does at startup, and the
// ClickHouse migration runner, which applies nothing, so the database stays
// without tables. It starts a server of its own, so it runs only with
// -old-server, which CI never passes:
//
//	GOFLAGS=-trimpath=false go test ./internal/app/migrate/clickhouse -run TestOldServerRefused -old-server -count=1 -v
func TestOldServerRefused(t *testing.T) {
	if !*oldServer {
		t.Skip("run with -old-server")
	}
	ctx := context.Background()
	ctr, err := tcclickhouse.Run(ctx, oldClickHouseImage,
		tcclickhouse.WithDatabase(""), tcclickhouse.WithUsername("default"), tcclickhouse.WithPassword("test"))
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start ClickHouse 26.5.1.882: %v", err)
	}
	connStr, err := ctr.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	u, err := url.Parse(connStr)
	if err != nil {
		t.Fatalf("parse connection string: %v", err)
	}
	u.Path = "/default"
	dsn := u.String()

	refused := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s on 26.5.1.882 succeeded, want a refusal naming 26.5.1.882 and 26.5.7.64", what)
			return
		}
		for _, want := range []string{"26.5.1.882", "26.5.7.64"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s on 26.5.1.882 failed with %q, which does not name %s", what, err, want)
			}
		}
	}

	conn, err := chdep.NewReaderPool(ctx, &chdep.Config{URL: dsn})
	if err == nil {
		_ = conn.Close()
	}
	refused("NewReaderPool", err)

	t.Setenv("CLICKHOUSE_URL", dsn)
	t.Chdir(repoRoot(t))
	refused("pug migrate", migrateclickhouse.Up(ctx, 0))

	db, err := sql.Open("clickhouse", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var tables []string
	rows, err := db.QueryContext(ctx, "SELECT name FROM system.tables WHERE database = currentDatabase() ORDER BY name")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) > 0 {
		t.Errorf("pug migrate on 26.5.1.882 left tables %q, want none", tables)
	}
}
