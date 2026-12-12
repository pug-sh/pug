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
-- writes only these two columns, hardlinking the rest of a wide part; a compact
-- part is rewritten whole.
--
-- The MATERIALIZE runs in the background (mutations_sync = 0): pug migrate's
-- client gives up on a statement after its read timeout, 300 s by default,
-- while a pass over a large table goes on, so waiting would fail the migration
-- and leave each retry to queue another pass. Its progress and any failure show
-- in system.mutations (latest_fail_reason). Until it finishes or is killed
-- (KILL MUTATION), later mutations on events wait behind it, erasure's ALTER
-- DELETE included, and Down cannot drop the two columns. Running this file
-- again adds nothing but queues another full pass.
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
SETTINGS mutations_sync = 0;

-- +goose Down

ALTER TABLE events
    DROP COLUMN IF EXISTS screen_name,
    DROP COLUMN IF EXISTS app_version;
