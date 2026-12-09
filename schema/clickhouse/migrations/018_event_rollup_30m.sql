-- +goose Up

-- A 30-minute event rollup in UTC (docs/architecture/utc-rollup.md). Its key is
-- the daily rollup's with a UTC bucket for the server-local day, so any reporting
-- timezone whose offset is a multiple of 30 minutes can be bucketed from it.
-- Table only: `pug clickhouse rebuild-rollup` creates its MV, because the MV's
-- cutover on insert_time, which splits rows between the MV and the backfill of
-- history, must be picked when the backfill runs. Nothing reads the table until
-- PUG_ROLLUP_30M_ENABLED is on.
CREATE TABLE IF NOT EXISTS dashboard_event_rollup_30m (
    project_id String,
    bucket     DateTime('UTC'),
    kind       LowCardinality(String),
    dim_name   LowCardinality(String),
    dim_value  String,
    cookieless UInt8,
    bot        UInt8,
    cnt        SimpleAggregateFunction(sum, UInt64),
    uniq_state AggregateFunction(uniq, String)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(bucket)
ORDER BY (project_id, kind, dim_name, bucket, dim_value, cookieless, bot);

-- +goose Down

DROP VIEW IF EXISTS dashboard_event_rollup_30m_mv;
DROP TABLE IF EXISTS dashboard_event_rollup_30m;
