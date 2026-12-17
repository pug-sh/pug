-- +goose Up

-- A 30-minute rollup of numeric custom properties in UTC
-- (docs/architecture/numeric-rollup.md). Per project, bucket, kind and bot it
-- holds the count, sum, minimum and maximum of each property's values that read
-- as numbers, and a row under the property $__events__ that counts every event,
-- so SUM, AVG, MIN and MAX tiles can be read without scanning events. Its bucket
-- is the 30-minute event rollup's. Table only: migration 022, in Go, creates its
-- MV, because the MV's cutover on insert_time, which splits rows between the MV
-- and the backfill of history, must be picked when the backfill runs. Nothing
-- reads the table until PUG_ROLLUP_30M_ENABLED is on.
CREATE TABLE IF NOT EXISTS dashboard_numeric_rollup_30m (
    project_id String,
    bucket     DateTime('UTC'),
    kind       LowCardinality(String),
    property   LowCardinality(String),
    bot        UInt8,
    cnt        SimpleAggregateFunction(sum, UInt64),
    value_sum  SimpleAggregateFunction(sum, Float64),
    value_min  SimpleAggregateFunction(min, Float64),
    value_max  SimpleAggregateFunction(max, Float64)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(bucket)
ORDER BY (project_id, kind, property, bucket, bot);

-- +goose Down

-- Every view before the tables, so none is left writing into a missing table,
-- which would fail every insert into events: a failed build leaves its
-- building view, and a stopped rebuild its copy and the copy's view. The lock
-- goes too, which a run can leave behind (numeric-rollup.md, section 3). The
-- rollup's tables drop past ClickHouse's limit on the size of a table it drops,
-- 50 GB unless the server sets it; the lock is a Memory table, which it doesn't
-- check.
DROP VIEW IF EXISTS dashboard_numeric_rollup_30m_mv;
DROP VIEW IF EXISTS dashboard_numeric_rollup_30m_mv_building;
DROP VIEW IF EXISTS dashboard_numeric_rollup_30m_next_mv;
DROP TABLE IF EXISTS dashboard_numeric_rollup_30m_next SETTINGS max_table_size_to_drop = 0;
DROP TABLE IF EXISTS dashboard_numeric_rollup_30m_build_lock;
DROP TABLE IF EXISTS dashboard_numeric_rollup_30m SETTINGS max_table_size_to_drop = 0;
