package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/schema/clickhouse/migrations"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// TestIntegration_Migration019 runs migration 019 through goose, as `pug
// migrate` does, over a database the harness migrated. It keeps a rollup that is
// already built, and starts over one a build left unfinished.
func TestIntegration_Migration019(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	db, err := sql.Open("clickhouse", ch.URL)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	provider, err := goose.NewProvider(goose.DialectClickHouse, db, os.DirFS("."),
		goose.WithGoMigrations(migrations.Go()...), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	built := func(want bool) {
		t.Helper()
		got, err := rollup30m.Built(ctx, db)
		if err != nil {
			t.Fatalf("Built: %v", err)
		}
		if got != want {
			t.Fatalf("Built = %t, want %t", got, want)
		}
	}
	count := func(query string) uint64 {
		t.Helper()
		var n uint64
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	down := func() {
		t.Helper()
		if _, err := provider.DownTo(ctx, 18); err != nil {
			t.Fatalf("DownTo(18): %v", err)
		}
		built(false)
		if n := count("SELECT count() FROM " + rollup30m.Table); n != 0 {
			t.Fatalf("down left %d rows in the rollup", n)
		}
	}
	up := func() {
		t.Helper()
		res, err := provider.UpByOne(ctx)
		if err != nil {
			t.Fatalf("UpByOne: %v", err)
		}
		if v := res.Source.Version; v != 19 {
			t.Fatalf("UpByOne applied %d, want 19", v)
		}
		built(true)
	}
	const marker = "INSERT INTO " + rollup30m.Table +
		" (project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)" +
		" SELECT 'proj_marker', toDateTime('2026-12-01 00:00:00', 'UTC'), 'page_view', '$__total__', '', 0, 0, 1, uniqState('m')"
	const markers = "SELECT count() FROM " + rollup30m.Table + " WHERE project_id = 'proj_marker'"

	built(true)

	t.Run("keeps a built rollup", func(t *testing.T) {
		down()
		// Built ahead of the upgrade, as `pug clickhouse rebuild-rollup` does.
		if err := rollup30m.Build(ctx, db, rollup30m.Options{}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		if _, err := db.ExecContext(ctx, marker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		up()
		if n := count(markers); n != 1 {
			t.Errorf("019 rebuilt a built rollup: %d marker rows, want 1", n)
		}
	})

	t.Run("starts over an unfinished build", func(t *testing.T) {
		down()
		if _, err := db.ExecContext(ctx,
			"INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time) VALUES (generateUUIDv4(), 'proj_cut', 'u1', 'page_view', generateUUIDv4(), now64(3))"); err != nil {
			t.Fatalf("insert event: %v", err)
		}
		cutOff := errors.New("cut off")
		if err := rollup30m.Build(ctx, db, rollup30m.Options{
			Wait: func(context.Context, time.Time) error { return cutOff },
		}); !errors.Is(err, cutOff) {
			t.Fatalf("Build = %v, want the wait's error", err)
		}
		// What a cut-off backfill leaves behind.
		if _, err := db.ExecContext(ctx, marker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		// With events empty, 019's build takes no wait.
		if _, err := db.ExecContext(ctx, "TRUNCATE TABLE events SYNC"); err != nil {
			t.Fatalf("truncate events: %v", err)
		}
		up()
		if n := count(markers); n != 0 {
			t.Errorf("019 kept an unfinished build's rows: %d marker rows, want 0", n)
		}
		if n := count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name LIKE '" + rollup30m.View + "%'"); n != 1 {
			t.Errorf("%d views after 019, want 1", n)
		}
	})
}
