-- +goose Up

-- Copies of two event properties in columns of their own, so reads skip the
-- property maps: screen_name holds the custom key screenName, the field the
-- SDKs send on screen_view, and app_version holds the auto key $appVersion.
-- Each expression is exactly the map read PropertyExpr builds for its key, so
-- reading the column gives the value the map read gave (pinned by
-- TestCopiedPropertyColumnsMatchMigration020). Keep in sync with
-- internal/core/clickhouse/copied_columns.go (copiedPropertyColumns).
--
-- The keys stay in their maps, so the explorer, the filter schema and
-- property_keys_event_monthly see no change. These are MATERIALIZED copies,
-- not promoted columns that ingest splits out of a map: ClickHouse fills them
-- on every insert and refuses an INSERT that names one, so EventsInsertStmt
-- never lists them.
--
-- Parts written before this migration compute both columns on read until the
-- MATERIALIZE below writes them, so every value is right from the ALTER on, and
-- the MATERIALIZE only makes the old parts fast. It reads the two maps and
-- writes only these two columns, hardlinking the rest of each part, and
-- mutations_sync = 2 holds the migration until it has finished, so a failure
-- fails the migration. Both statements are safe to run again.
--
-- A DateTime64 value under either key becomes text in the server's time zone
-- when the row is written, as the map read renders it at query time. pug sets
-- no session_timezone, so the two agree unless the server's zone changes.
ALTER TABLE events
    ADD COLUMN IF NOT EXISTS screen_name String
        MATERIALIZED ifNull(CAST(custom_properties['screenName'] AS Nullable(String)), '')
        COMMENT 'Copy of the custom key screenName, the screen_view field the SDKs send. A custom key spelled screen_name is a different key and stays in custom_properties.',
    ADD COLUMN IF NOT EXISTS app_version LowCardinality(String)
        MATERIALIZED coalesce(nullIf(CAST(auto_properties['$appVersion'] AS Nullable(String)), ''), '')
        COMMENT 'Copy of the auto key $appVersion.';

ALTER TABLE events MATERIALIZE COLUMN screen_name, MATERIALIZE COLUMN app_version
SETTINGS mutations_sync = 2;

-- +goose Down

ALTER TABLE events
    DROP COLUMN IF EXISTS screen_name,
    DROP COLUMN IF EXISTS app_version;
