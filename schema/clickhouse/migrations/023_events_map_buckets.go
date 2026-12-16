package migrations

import (
	"context"
	"database/sql"
	"fmt"

	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// checkVersion is the version check 023 runs; tests swap it.
var checkVersion = chdep.CheckVersion

// upEventsMapBuckets has events store its two property maps in buckets, so a
// read of one key reads one bucket of a map instead of all of it
// (docs/architecture/map-buckets.md). It first refuses a server below the
// floor, which would return a bucketed map's keys out of the order written.
//
// Only the table's settings change, so it finishes at once on any size of
// table. Inserts keep writing plain parts, since a part an insert writes is a
// zero-level part, and a stored part takes buckets when a merge rewrites it.
// ClickHouse takes these settings per table, not per column, so both maps
// move together.
//
// The check and the ALTER share one connection, so the server whose version
// passed is the server the ALTER changes, even behind a proxy that sends each
// connection to a different server.
func upEventsMapBuckets(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to ClickHouse: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
		return fmt.Errorf("read the ClickHouse version: %w", err)
	}
	if err := checkVersion(ctx, version); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `ALTER TABLE events MODIFY SETTING
		map_serialization_version = 'with_buckets',
		map_serialization_version_for_zero_level_parts = 'basic',
		map_buckets_strategy = 'linear',
		map_buckets_coefficient = 1,
		map_buckets_min_avg_size = 1`)
	return err
}

// downEventsMapBuckets takes the settings off. A part already written in
// buckets keeps them until a merge rewrites it, and reads the same meanwhile.
func downEventsMapBuckets(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `ALTER TABLE events RESET SETTING
		map_serialization_version,
		map_serialization_version_for_zero_level_parts,
		map_buckets_strategy,
		map_buckets_coefficient,
		map_buckets_min_avg_size`)
	return err
}
