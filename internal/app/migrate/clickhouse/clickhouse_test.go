package clickhouse_test

import (
	"context"
	"database/sql"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/rs/xid"

	migrateclickhouse "github.com/pug-sh/pug/internal/app/migrate/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// legacyVersion is the last migration the runner applied through goose's global
// API, before it took a goose provider.
const legacyVersion = 17

// versionRow is one row of goose_db_version.
type versionRow struct {
	version int64
	applied uint8
	tstamp  time.Time
}

// versions reads goose_db_version, ordered by version.
func versions(ctx context.Context, t *testing.T, db *sql.DB) []versionRow {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT version_id, is_applied, tstamp FROM goose_db_version ORDER BY version_id, tstamp")
	if err != nil {
		t.Fatalf("read goose_db_version: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []versionRow
	for rows.Next() {
		var r versionRow
		if err := rows.Scan(&r.version, &r.applied, &r.tstamp); err != nil {
			t.Fatalf("scan goose_db_version: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("goose_db_version rows: %v", err)
	}
	return out
}

// checkVersions fails unless rows hold each of want once, applied, in order.
func checkVersions(t *testing.T, rows []versionRow, want []int64) {
	t.Helper()
	got := make([]int64, 0, len(rows))
	for _, r := range rows {
		got = append(got, r.version)
		if r.applied != 1 {
			t.Errorf("version %d has is_applied %d, want 1", r.version, r.applied)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("goose_db_version holds versions %v, want %v once each", got, want)
	}
}

// fileVersions returns goose's version 0 and the version of every numbered
// migration in the repository's ClickHouse migrations directory up to last, in
// order. The numbers need not run on: one another branch holds is skipped.
func fileVersions(t *testing.T, root string, last int64) []int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "schema", "clickhouse", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	numbered := regexp.MustCompile(`^(\d+)_.*\.(sql|go)$`)
	out := []int64{0}
	for _, e := range entries {
		m := numbered.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if n <= last {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// repoRoot is the module root: the runner finds schema/clickhouse/migrations
// under its working directory, as it does in the image.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's directory")
		}
		dir = parent
	}
}

// legacyDir copies the SQL migrations up to legacyVersion into a directory of
// their own: what the migrations directory held when the global API last ran.
func legacyDir(t *testing.T, root string) string {
	t.Helper()
	src := filepath.Join(root, "schema", "clickhouse", "migrations")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	numbered := regexp.MustCompile(`^(\d+)_.*\.sql$`)
	for _, e := range entries {
		m := numbered.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if n, _ := strconv.Atoi(m[1]); n > legacyVersion {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// The runner reads the version history goose's global API wrote, as a database
// it migrated through 017 holds, and applies only what is newer, each migration
// once, leaving every earlier row as it was. Misreading that history would
// rerun old migrations on every such database at its next deploy. The migrate
// job runs on every deploy, so a second run applies nothing.
func TestIntegration_UpgradesADatabaseTheGlobalAPIMigrated(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	root := repoRoot(t)

	// An empty database of its own on the same server: the harness migrated the
	// test's database already.
	name := "upgrade_" + xid.New().String()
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

	// As the runner used to: the global API over the SQL files.
	if err := goose.SetDialect("clickhouse"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(ctx, db, legacyDir(t, root)); err != nil {
		t.Fatalf("migrate with the global API: %v", err)
	}
	before := versions(ctx, t, db)
	checkVersions(t, before, fileVersions(t, root, legacyVersion))

	t.Setenv("CLICKHOUSE_URL", dsn)
	t.Chdir(root)
	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up: %v", err)
	}
	after := versions(ctx, t, db)
	checkVersions(t, after, fileVersions(t, root, math.MaxInt64))
	if n := len(before); len(after) < n || !slices.Equal(after[:n], before) {
		t.Errorf("the rows through %d changed:\nbefore %v\n after %v", legacyVersion, before, after)
	}
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		built, err := r.Built(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if !built {
			t.Errorf("the migrations didn't build %s", r.Table())
		}
	}

	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if again := versions(ctx, t, db); !slices.Equal(again, after) {
		t.Errorf("a second run changed goose_db_version:\nfirst  %v\nsecond %v", after, again)
	}
}
