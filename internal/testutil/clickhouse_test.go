package testutil

import (
	"errors"
	"maps"
	"slices"
	"testing"
)

// TestReplayedClickHouseMatchesTemplate guards the schema replay: a test database
// must hold the same tables, columns and goose history as the migrated template.
func TestReplayedClickHouseMatchesTemplate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := SetupClickHouse(t)
	sc := chContainer.get(t)

	var db string
	if err := ch.Conn.QueryRow(t.Context(), "select currentDatabase()").Scan(&db); err != nil {
		t.Fatalf("current database: %v", err)
	}
	read := func(query, db string) []string {
		var out []string
		if err := sc.admin.QueryRowContext(t.Context(), query, db).Scan(&out); err != nil {
			t.Fatalf("read schema of %s: %v", db, err)
		}
		return out
	}
	for _, query := range []string{
		`select arraySort(groupArray(concat(name, ' ', ifNull(toString(total_rows), ''), ' ',
			replaceAll(create_table_query, concat(database, '.'), ''))))
		from system.tables where database = ? and not startsWith(name, '.inner')`,
		`select arraySort(groupArray(concat(table, ' ', toString(position), ' ', name, ' ', type, ' ',
			default_kind, ' ', default_expression, ' ', compression_codec)))
		from system.columns where database = ? and not startsWith(table, '.inner')`,
	} {
		if got, want := read(query, db), read(query, sc.template); !slices.Equal(got, want) {
			t.Errorf("replayed database differs from the template:\n got %q\nwant %q", got, want)
		}
	}
}

// TestTableSettings checks that TableSettings reads each value whole, so a
// check for 1 can't pass on 10, and keeps a quoted value's quotes.
func TestTableSettings(t *testing.T) {
	q := "CREATE TABLE db.events (`k` UInt64, `m` Map(String, String)) ENGINE = MergeTree ORDER BY k " +
		"SETTINGS index_granularity = 8192, map_serialization_version = 'with_buckets', map_buckets_coefficient = 10"
	want := map[string]string{
		"index_granularity":         "8192",
		"map_serialization_version": "'with_buckets'",
		"map_buckets_coefficient":   "10",
	}
	if got := TableSettings(q); !maps.Equal(got, want) {
		t.Errorf("TableSettings = %v, want %v", got, want)
	}
	if got := TableSettings("CREATE TABLE db.t (`k` UInt64) ENGINE = Memory"); len(got) != 0 {
		t.Errorf("TableSettings of a query without SETTINGS = %v, want none", got)
	}
}

// TestReplayedEventsTableHasMapBuckets checks that a test database's events
// table carries the settings migration 021 sets, so every test's merges write
// its maps in buckets, as a migrated database's do.
func TestReplayedEventsTableHasMapBuckets(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := SetupClickHouse(t)
	var q string
	if err := ch.Conn.QueryRow(t.Context(),
		"select create_table_query from system.tables where database = currentDatabase() and name = 'events'",
	).Scan(&q); err != nil {
		t.Fatalf("read events' create query: %v", err)
	}
	settings := TableSettings(q)
	for name, want := range map[string]string{
		"map_serialization_version":                      "'with_buckets'",
		"map_serialization_version_for_zero_level_parts": "'basic'",
		"map_buckets_strategy":                           "'linear'",
		"map_buckets_coefficient":                        "1",
		"map_buckets_min_avg_size":                       "1",
	} {
		if got, ok := settings[name]; !ok {
			t.Errorf("the replayed events table does not set %s:\n%s", name, q)
		} else if got != want {
			t.Errorf("the replayed events table sets %s = %s, want %s:\n%s", name, got, want, q)
		}
	}
}

func TestReplaySchemaRefusesTemplateReference(t *testing.T) {
	sc := &sharedClickHouse{
		template: "pug_template_x",
		schema:   []string{"CREATE TABLE pug_template_x.m (k String) ENGINE = Merge('pug_template_x', '^e')"},
	}
	if err := sc.replaySchema(t.Context(), "test_y"); !errors.Is(err, errTemplateReference) {
		t.Fatalf("replaySchema = %v, want errTemplateReference", err)
	}
}

// TestSetupClickHouseISTReadsColumnsInServerZone pins what the IST server is for:
// a zone-less date expression over occur_time runs in the server's zone, which
// isn't UTC. A session_timezone setting on the UTC server would not do this; it
// leaves columns in the server's zone.
func TestSetupClickHouseISTReadsColumnsInServerZone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := SetupClickHouseIST(t)
	ctx := t.Context()

	var zone string
	if err := ch.Conn.QueryRow(ctx, "select timezone()").Scan(&zone); err != nil {
		t.Fatalf("server timezone: %v", err)
	}
	if zone != NonUTCServerTimeZone {
		t.Fatalf("timezone() = %q, want %q", zone, NonUTCServerTimeZone)
	}

	// 2026-01-01 20:00 UTC is 2026-01-02 01:30 in IST.
	if err := ch.Conn.Exec(ctx, "create table zone_probe (t DateTime64(3)) engine = Memory"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := ch.Conn.Exec(ctx, "insert into zone_probe values (toDateTime64(1767297600, 3, 'UTC'))"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var local, utc string
	if err := ch.Conn.QueryRow(ctx, "select toString(toDate(t)), toString(toDate(t, 'UTC')) from zone_probe").Scan(&local, &utc); err != nil {
		t.Fatalf("read: %v", err)
	}
	if local != "2026-01-02" || utc != "2026-01-01" {
		t.Errorf("zone-less date %s, UTC date %s; want 2026-01-02 and 2026-01-01", local, utc)
	}
}
