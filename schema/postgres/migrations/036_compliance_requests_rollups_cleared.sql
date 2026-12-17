-- +goose Up
-- pug cron rollups rebuilds the 30-minute rollups while an erasure's values wait
-- in them. See docs/architecture/rollup-erasure.md.

-- When a rebuild that started after the request completed made both 30-minute
-- rollups live without its erased events. Null while the request waits, and for
-- every request that never needs it: an export or a failed erasure. A completed
-- erasure that found no events waits too, since its count is read at the freeze
-- and an event that arrives before the delete is queued still reaches the
-- rollups.
alter table compliance_requests
  add column rollups_cleared_at timestamptz,
  add constraint compliance_requests_rollups_cleared_check
    check (rollups_cleared_at is null or (kind = 'erase' and status = 'completed'));

-- The job reads the waiting requests, oldest first.
create index compliance_requests_rollups_waiting on compliance_requests (completed_at)
  where kind = 'erase' and status = 'completed' and rollups_cleared_at is null;

-- +goose Down
-- Drops the record of when each request's values left the rollups.
-- docs/architecture/rollup-erasure.md, section 9, says how to keep it.
drop index if exists compliance_requests_rollups_waiting;
alter table compliance_requests
  drop constraint if exists compliance_requests_rollups_cleared_check,
  drop column if exists rollups_cleared_at;
