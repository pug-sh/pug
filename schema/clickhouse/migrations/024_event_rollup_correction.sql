-- +goose Up

-- What a repair adds to an event rollup's counts, or takes off them. A view sees
-- each insert alone, so cnt counts an event that was sent twice twice, for good.
-- The events of a row are cnt plus correction, and correction is 0 wherever no
-- repair wrote anything (docs/architecture/clickhouse.md). The views and a rebuild
-- name their columns, so they leave it at 0. Adding it rewrites no part.
ALTER TABLE dashboard_event_rollup_daily
    ADD COLUMN IF NOT EXISTS correction SimpleAggregateFunction(sum, Int64);

ALTER TABLE dashboard_event_rollup_30m
    ADD COLUMN IF NOT EXISTS correction SimpleAggregateFunction(sum, Int64);

-- +goose Down

ALTER TABLE dashboard_event_rollup_30m DROP COLUMN IF EXISTS correction;

ALTER TABLE dashboard_event_rollup_daily DROP COLUMN IF EXISTS correction;
