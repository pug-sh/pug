package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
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
	"github.com/pug-sh/pug/internal/wellknown"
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
	// Migration 025 adds it, and today's insert of an event names it.
	if _, err := db.ExecContext(ctx, "ALTER TABLE events ADD COLUMN passive Bool"); err != nil {
		t.Fatalf("add the passive column: %v", err)
	}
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

// TestMigrationsKeepTheRestOfTheActivityView compares the activity view of migrations 022 and 025, and the one that each
// Down restores, with the one from before. MODIFY QUERY states the whole query again, and a line lost on the way leaves
// its column empty from then on, with no error anywhere.
func TestMigrationsKeepTheRestOfTheActivityView(t *testing.T) {
	// view returns the query that half of a migration gives the view, on one line.
	view := func(half string) string {
		t.Helper()
		_, query, found := strings.Cut(half, "ALTER TABLE distinct_id_activity_states_mv MODIFY QUERY")
		query, _, ended := strings.Cut(query, ";")
		if !found || !ended {
			t.Fatal("a half of the migration doesn't change the view")
		}
		return strings.Join(strings.Fields(query), " ")
	}
	halves := func(file string) (up, down string) {
		t.Helper()
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		up, down, found := strings.Cut(string(text), "-- +goose Down")
		if !found {
			t.Fatalf("%s has no goose Down marker", file)
		}
		return up, down
	}
	_, lastKnown := chq.LastKnownStates()
	_, active := chq.ActiveStates()
	for _, m := range []struct {
		file, before string
		added        []string
	}{
		{"022_last_known_place_and_client.sql", "013_activity_states_bot.sql", lastKnown},
		{"025_passive_events.sql", "022_last_known_place_and_client.sql", active},
	} {
		before, _ := halves(m.before)
		want := view(before)
		up, down := halves(m.file)
		if got := view(down); got != want {
			t.Errorf("the Down of %s restores\n  %s\nwant %s's\n  %s", m.file, got, m.before, want)
		}
		got := view(up)
		for _, column := range m.added {
			got = strings.Replace(got, column+", ", "", 1)
		}
		if got != want {
			t.Errorf("without its new columns, the view of %s is\n  %s\nwant %s's\n  %s", m.file, got, m.before, want)
		}
	}
}

// TestPassiveDefaultMatchesTheCatalog has ClickHouse say of every kind in pug's catalog whether events.passive is on by
// default. An event from before the column has only that, and so has one from a worker of an older version. A kind that
// gets or loses the option needs a migration that changes the default.
func TestPassiveDefaultMatchesTheCatalog(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	var passive string
	if err := ch.Conn.QueryRow(t.Context(), "SELECT default_expression FROM system.columns WHERE database = currentDatabase() AND table = 'events' AND name = 'passive'").Scan(&passive); err != nil {
		t.Fatalf("read the default: %v", err)
	}
	kinds := append(slices.Collect(maps.Keys(wellknown.Events())), "order_shipped")
	rows, err := ch.Conn.Query(t.Context(), "SELECT kind, toBool("+passive+") FROM (SELECT arrayJoin(?) AS kind)", kinds)
	if err != nil {
		t.Fatalf("ask for the default of each kind: %v", err)
	}
	defer func() { _ = rows.Close() }()
	asked, on := 0, 0
	for rows.Next() {
		var kind string
		var got bool
		if err := rows.Scan(&kind, &got); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if want := wellknown.Passive(kind); got != want {
			t.Errorf("%s is passive by default: %t, want %t as in the catalog", kind, got, want)
		}
		asked++
		if got {
			on++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("ask for the default of each kind: %v", err)
	}
	if asked != len(kinds) || on == 0 {
		t.Errorf("asked for %d of %d kinds, %d passive", asked, len(kinds), on)
	}
}
