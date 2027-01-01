package clickhouse_test

import (
	"context"
	"database/sql"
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

// checkVersions fails unless rows hold versions 0 to last, once each, all applied.
func checkVersions(t *testing.T, rows []versionRow, last int64) {
	t.Helper()
	got := make([]int64, 0, len(rows))
	for _, r := range rows {
		got = append(got, r.version)
		if r.applied != 1 {
			t.Errorf("version %d has is_applied %d, want 1", r.version, r.applied)
		}
	}
	want := make([]int64, 0, last+1)
	for v := range last + 1 {
		want = append(want, v)
	}
	if !slices.Equal(got, want) {
		t.Errorf("goose_db_version holds versions %v, want %v once each", got, want)
	}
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

// emptyDatabase creates a database on the test server, whose own ones the harness
// has migrated already, and returns its URL.
func emptyDatabase(t *testing.T) *url.URL {
	t.Helper()
	ch := testutil.SetupClickHouse(t)
	name := "upgrade_" + xid.New().String()
	if err := ch.Conn.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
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
	return u
}

// The runner reads the version history goose's global API wrote, as a database
// it migrated through 017 holds, and applies only what is newer: 018 through
// 021, once each, leaving every earlier row as it was. Misreading that history would
// rerun old migrations on every such database at its next deploy. The migrate
// job runs on every deploy, so a second run applies nothing.
func TestIntegration_UpgradesADatabaseTheGlobalAPIMigrated(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	root := repoRoot(t)
	dsn := emptyDatabase(t).String()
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
	checkVersions(t, before, legacyVersion)

	t.Setenv("CLICKHOUSE_URL", dsn)
	t.Chdir(root)
	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up: %v", err)
	}
	after := versions(ctx, t, db)
	checkVersions(t, after, 26)
	if n := len(before); len(after) < n || !slices.Equal(after[:n], before) {
		t.Errorf("the rows through %d changed:\nbefore %v\n after %v", legacyVersion, before, after)
	}
	built, err := rollup30m.Built(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !built {
		t.Error("019 didn't build the 30-minute rollup")
	}

	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if again := versions(ctx, t, db); !slices.Equal(again, after) {
		t.Errorf("a second run changed goose_db_version:\nfirst  %v\nsecond %v", after, again)
	}
}

// schema is how each table and view was created, goose's own aside.
func schema(ctx context.Context, t *testing.T, db *sql.DB) string {
	t.Helper()
	var out string
	if err := db.QueryRowContext(ctx, `SELECT arrayStringConcat(arraySort(groupArray(create_table_query)), '\n')
		FROM system.tables WHERE database = currentDatabase() AND name != 'goose_db_version'`).Scan(&out); err != nil {
		t.Fatalf("read the schema: %v", err)
	}
	return out
}

// newDatabase gives the runner an empty database, with params in its address too, and
// opens it without them.
func newDatabase(t *testing.T, params map[string]string) *sql.DB {
	t.Helper()
	u := emptyDatabase(t)
	db, err := sql.Open("clickhouse", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := u.Query()
	for name, value := range params {
		q.Set(name, value)
	}
	u.RawQuery = q.Encode()
	t.Setenv("CLICKHOUSE_URL", u.String())
	t.Chdir(repoRoot(t))
	return db
}

// All migrations go up, and the last one down and up again, which leaves the schema
// as it was. If the context has no deadline, the driver gives up on a statement
// after its read_timeout, five minutes unless set. It also refuses a connection that
// is as old as its conn_max_lifetime, an hour unless set. Here both are a millisecond.
func TestIntegration_MigrationsOutlastTheDriversTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := t.Context()
	db := newDatabase(t, map[string]string{"read_timeout": "1ms", "conn_max_lifetime": "1ms"})

	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up: %v", err)
	}
	all, before := versions(ctx, t, db), schema(ctx, t, db)
	last := all[len(all)-1].version

	if err := migrateclickhouse.Down(ctx, 1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	checkVersions(t, versions(ctx, t, db), last-1)

	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	checkVersions(t, versions(ctx, t, db), last)
	if after := schema(ctx, t, db); after != before {
		t.Errorf("migration %d, down and up again, changed the schema:\nbefore %s\n after %s", last, before, after)
	}
}

// Migration 023 waits for an insert that is under way, here for three seconds. ClickHouse
// closes a connection that had nothing to do for its idle_connection_timeout, an hour
// unless set and here a second, and goose's own has nothing to do meanwhile.
func TestIntegration_UpGoesOnAfterALongMigration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := t.Context()
	db := newDatabase(t, map[string]string{"idle_connection_timeout": "1"})
	if err := migrateclickhouse.Up(ctx, 22); err != nil {
		t.Fatalf("Up to 22: %v", err)
	}
	checkVersions(t, versions(ctx, t, db), 22)

	insert, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := insert.PrepareContext(ctx, "INSERT INTO events (project_id)"); err != nil {
		t.Fatalf("start an insert: %v", err)
	}
	time.AfterFunc(3*time.Second, func() { _ = insert.Rollback() })
	if err := migrateclickhouse.Up(ctx, 0); err != nil {
		t.Errorf("Up: %v", err)
	}
}
