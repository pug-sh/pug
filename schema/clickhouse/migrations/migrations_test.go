package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/schema/clickhouse/migrations"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// TestIntegration_Migration019 runs migration 019, which builds the event
// rollup, as testBuildMigration describes.
func TestIntegration_Migration019(t *testing.T) {
	testBuildMigration(t, rollup30m.Events, 19,
		"(project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)"+
			" SELECT 'proj_marker', toDateTime('2026-12-01 00:00:00', 'UTC'), 'page_view', '$__total__', '', 0, 0, 1, uniqState('m')")
}

// TestIntegration_MigrationNumericBuild runs migration 022, which builds the
// numeric rollup, as testBuildMigration describes.
func TestIntegration_MigrationNumericBuild(t *testing.T) {
	testBuildMigration(t, rollup30m.Numeric, 22,
		"(project_id, bucket, kind, property, bot, cnt, value_sum, value_min, value_max)"+
			" SELECT 'proj_marker', toDateTime('2026-12-01 00:00:00', 'UTC'), 'page_view', '"+rollup30m.EventRowProperty+"', 0, 1, 0, 0, 0")
}

// testBuildMigration runs version, the migration that builds r, through goose,
// as `pug migrate` does, over a database the harness migrated. It keeps a rollup
// that is already built, and starts over one a build left unfinished, and the
// migration before it, which creates r's table, drops what a failed build left.
// marker is the column list and SELECT of an INSERT of one row into r's table.
func testBuildMigration(t *testing.T, r *rollup30m.Rollup, version int64, marker string) {
	t.Helper()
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
		got, err := r.Built(ctx, db)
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
		if _, err := provider.DownTo(ctx, version-1); err != nil {
			t.Fatalf("DownTo(%d): %v", version-1, err)
		}
		built(false)
		if n := count("SELECT count() FROM " + r.Table()); n != 0 {
			t.Fatalf("down left %d rows in the rollup", n)
		}
	}
	up := func() {
		t.Helper()
		res, err := provider.UpByOne(ctx)
		if err != nil {
			t.Fatalf("UpByOne: %v", err)
		}
		if v := res.Source.Version; v != version {
			t.Fatalf("UpByOne applied %d, want %d", v, version)
		}
		built(true)
	}
	insertMarker := "INSERT INTO " + r.Table() + " " + marker
	// cutOffBuild writes an event, so a build has history to backfill, and cuts a
	// build off in its wait, which leaves its view behind for the next build.
	cutOffBuild := func(t *testing.T) {
		t.Helper()
		if _, err := db.ExecContext(ctx, insertEvent); err != nil {
			t.Fatalf("insert event: %v", err)
		}
		cutOff := errors.New("cut off")
		if err := r.Build(ctx, db, rollup30m.Options{
			Wait: func(context.Context, time.Time) error { return cutOff },
		}); !errors.Is(err, cutOff) {
			t.Fatalf("Build = %v, want the wait's error", err)
		}
	}
	markers := "SELECT count() FROM " + r.Table() + " WHERE project_id = 'proj_marker'"

	built(true)

	t.Run("keeps a built rollup", func(t *testing.T) {
		down()
		// Built ahead of the upgrade, as `pug clickhouse rebuild-rollup --truncate` does.
		if err := r.Build(ctx, db, rollup30m.Options{}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		if _, err := db.ExecContext(ctx, insertMarker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		up()
		if n := count(markers); n != 1 {
			t.Errorf("%d rebuilt a built rollup: %d marker rows, want 1", version, n)
		}
	})

	t.Run("starts over an unfinished build", func(t *testing.T) {
		down()
		cutOffBuild(t)
		// What a cut-off backfill leaves behind.
		if _, err := db.ExecContext(ctx, insertMarker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		// With events empty, the migration's build takes no wait.
		if _, err := db.ExecContext(ctx, "TRUNCATE TABLE events SYNC"); err != nil {
			t.Fatalf("truncate events: %v", err)
		}
		up()
		if n := count(markers); n != 0 {
			t.Errorf("%d kept an unfinished build's rows: %d marker rows, want 0", version, n)
		}
		if n := count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name LIKE '" + r.View() + "%'"); n != 1 {
			t.Errorf("%d views after %d, want 1", n, version)
		}
	})

	// A failed build leaves its view, and goose records nothing, so a down from
	// there runs the table's migration. Its down must drop that view, which
	// would otherwise write into a missing table and fail every insert into
	// events, and every other table and view of the rollup's builds.
	t.Run("the table's down drops a failed build", func(t *testing.T) {
		down()
		cutOffBuild(t)
		if _, err := provider.DownTo(ctx, version-2); err != nil {
			t.Fatalf("DownTo(%d): %v", version-2, err)
		}
		if n := count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name LIKE '" + r.Table() + "%'"); n != 0 {
			t.Errorf("%d of the rollup's tables and views remain after %d's down", n, version-1)
		}
		if _, err := db.ExecContext(ctx, insertEvent); err != nil {
			t.Errorf("insert into events after %d's down: %v", version-1, err)
		}
	})

	// A connection that sets max_table_size_to_drop to 1 stands in for a rollup
	// past ClickHouse's size limit, 50 GB by default: under it, ClickHouse
	// refuses to drop or empty a table that holds a row. Both downs still clear
	// a rollup that holds rows: version's, which empties the table, and the
	// table's, which drops it with what a failed build left.
	t.Run("the downs clear a rollup past the size limit", func(t *testing.T) {
		// With events empty, the build takes no wait.
		if _, err := db.ExecContext(ctx, "TRUNCATE TABLE events SYNC"); err != nil {
			t.Fatalf("truncate events: %v", err)
		}
		if _, err := provider.UpTo(ctx, version); err != nil {
			t.Fatalf("UpTo(%d): %v", version, err)
		}
		built(true)
		u, err := url.Parse(ch.URL)
		if err != nil {
			t.Fatalf("parse %s: %v", ch.URL, err)
		}
		q := u.Query()
		q.Set("max_table_size_to_drop", "1")
		u.RawQuery = q.Encode()
		limited, err := sql.Open("clickhouse", u.String())
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = limited.Close() })
		limitedProvider, err := goose.NewProvider(goose.DialectClickHouse, limited, os.DirFS("."),
			goose.WithGoMigrations(migrations.Go()...), goose.WithDisableGlobalRegistry(true))
		if err != nil {
			t.Fatalf("NewProvider: %v", err)
		}

		if _, err := db.ExecContext(ctx, insertMarker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		if _, err := limitedProvider.DownTo(ctx, version-1); err != nil {
			t.Fatalf("DownTo(%d) past the size limit: %v", version-1, err)
		}
		built(false)
		if n := count("SELECT count() FROM " + r.Table()); n != 0 {
			t.Fatalf("%d's down left %d rows in the rollup", version, n)
		}

		cutOffBuild(t)
		if _, err := db.ExecContext(ctx, insertMarker); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		if _, err := limitedProvider.DownTo(ctx, version-2); err != nil {
			t.Fatalf("DownTo(%d) past the size limit: %v", version-2, err)
		}
		if n := count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name LIKE '" + r.Table() + "%'"); n != 0 {
			t.Errorf("%d of the rollup's tables and views remain after %d's down", n, version-1)
		}
	})
}

// insertEvent writes one event stamped now.
const insertEvent = "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time)" +
	" VALUES (generateUUIDv4(), 'proj_cut', 'u1', 'page_view', generateUUIDv4(), now64(3))"

// TestIntegration_Migration020 runs migration 020 through goose over events
// written before it. Once its MATERIALIZE, which runs in the background, has
// finished, every existing row must read its copied values, stored in every
// part rather than computed on read, and Down then Up must leave the same.
// Each insert lands in a month of its own, so no merge can combine the parts:
// only the migration's MATERIALIZE can write the columns into them.
func TestIntegration_Migration020(t *testing.T) {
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

	type column struct{ typ, kind, comment string }
	columns := func(t *testing.T) map[string]column {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT name, type, default_kind, comment FROM system.columns
			WHERE database = currentDatabase() AND table = 'events' AND name IN ('screen_name', 'app_version')`)
		if err != nil {
			t.Fatalf("read columns: %v", err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]column{}
		for rows.Next() {
			var name string
			var c column
			if err := rows.Scan(&name, &c.typ, &c.kind, &c.comment); err != nil {
				t.Fatalf("scan column: %v", err)
			}
			out[name] = c
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read columns: %v", err)
		}
		return out
	}
	down := func(t *testing.T) {
		t.Helper()
		if _, err := provider.DownTo(ctx, 19); err != nil {
			t.Fatalf("DownTo(19): %v", err)
		}
		if got := columns(t); len(got) != 0 {
			t.Fatalf("columns after DownTo(19) = %v, want none", got)
		}
	}
	up := func(t *testing.T) {
		t.Helper()
		res, err := provider.UpByOne(ctx)
		if err != nil {
			t.Fatalf("UpByOne: %v", err)
		}
		if v := res.Source.Version; v != 20 {
			t.Fatalf("UpByOne applied %d, want 20", v)
		}
	}
	// settle waits until no mutation on events is left running, so the
	// MATERIALIZE that 020 queues has written its parts, and fails at once on a
	// mutation ClickHouse reports as failed.
	settle := func(t *testing.T) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for {
			var running uint64
			var failure string
			if err := db.QueryRowContext(ctx, `SELECT count(), anyIf(latest_fail_reason, latest_fail_reason != '')
				FROM system.mutations WHERE database = currentDatabase() AND table = 'events' AND NOT is_done`,
			).Scan(&running, &failure); err != nil {
				t.Fatalf("read mutations: %v", err)
			}
			switch {
			case running == 0:
				return
			case failure != "":
				t.Fatalf("a mutation on events failed: %s", failure)
			case time.Now().After(deadline):
				t.Fatalf("%d mutations on events still running after a minute", running)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	text := func(v string) chcol.Variant { return chcol.NewVariantWithType(v, "String") }
	insert := func(t *testing.T, at time.Time) {
		t.Helper()
		batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
		if err != nil {
			t.Fatalf("prepare batch: %v", err)
		}
		rows := []struct{ auto, custom map[string]chcol.Variant }{
			{map[string]chcol.Variant{"$appVersion": text("2.1.0")}, map[string]chcol.Variant{"screenName": text("Home")}},
			{
				map[string]chcol.Variant{"$appVersion": chcol.NewVariantWithType(1.5, "Float64")},
				map[string]chcol.Variant{"screenName": chcol.NewVariantWithType(int64(42), "Int64")},
			},
			{nil, nil},
		}
		for i, r := range rows {
			if err := batch.Append(chq.PrepareEventInsertArgs(
				uuid.NewString(), "proj_020", "u1", "screen_view", r.auto, r.custom,
				at.Add(time.Duration(i)*time.Hour), uuid.NewString(),
			)...); err != nil {
				t.Fatalf("append: %v", err)
			}
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	check := func(t *testing.T) {
		t.Helper()
		got := columns(t)
		for name, want := range map[string]struct{ typ, key string }{
			"screen_name": {"String", "screenName"},
			"app_version": {"LowCardinality(String)", "$appVersion"},
		} {
			c, ok := got[name]
			switch {
			case !ok:
				t.Errorf("events has no %s column", name)
			case c.typ != want.typ || c.kind != "MATERIALIZED":
				t.Errorf("%s is %s %s, want %s MATERIALIZED", name, c.typ, c.kind, want.typ)
			case !strings.Contains(c.comment, want.key):
				t.Errorf("%s comment %q does not name %s", name, c.comment, want.key)
			}
		}
		var parts, withScreen, withApp uint64
		if err := db.QueryRowContext(ctx, `SELECT
			(SELECT count() FROM system.parts WHERE database = currentDatabase() AND table = 'events' AND active),
			(SELECT count() FROM system.parts_columns WHERE database = currentDatabase() AND table = 'events' AND active AND column = 'screen_name'),
			(SELECT count() FROM system.parts_columns WHERE database = currentDatabase() AND table = 'events' AND active AND column = 'app_version')`,
		).Scan(&parts, &withScreen, &withApp); err != nil {
			t.Fatalf("read parts: %v", err)
		}
		if parts < 2 || withScreen != parts || withApp != parts {
			t.Errorf("of %d active parts, %d store screen_name and %d app_version, want all of at least 2", parts, withScreen, withApp)
		}
		rows, err := db.QueryContext(ctx, "SELECT screen_name, app_version FROM events ORDER BY occur_time")
		if err != nil {
			t.Fatalf("read values: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var values []string
		for rows.Next() {
			var screen, app string
			if err := rows.Scan(&screen, &app); err != nil {
				t.Fatalf("scan values: %v", err)
			}
			values = append(values, screen+"|"+app)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read values: %v", err)
		}
		want := []string{"Home|2.1.0", "42|1.5", "|", "Home|2.1.0", "42|1.5", "|"}
		if !slices.Equal(values, want) {
			t.Errorf("screen_name|app_version by occur_time = %q, want %q", values, want)
		}
	}

	down(t)
	insert(t, time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))
	insert(t, time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC))
	up(t)
	settle(t)
	check(t)

	down(t)
	up(t)
	settle(t)
	check(t)
}
