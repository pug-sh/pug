-- +goose Up
-- pug cron rollups rebuilds the 30-minute rollups while an erasure's values wait
-- in them. See docs/architecture/rollup-erasure.md.

-- When a rebuild that started after the request completed made both 30-minute
-- rollups live without its erased events. Null while the request waits, and for
-- every request that never needs it: an export, a failed erasure, or one that
-- found no events.
alter table compliance_requests
  add column rollups_cleared_at timestamptz,
  add constraint compliance_requests_rollups_cleared_check
    check (rollups_cleared_at is null or (kind = 'erase' and status = 'completed'));

-- The job reads the waiting requests, oldest first.
create index compliance_requests_rollups_waiting on compliance_requests (completed_at)
  where kind = 'erase' and status = 'completed' and events_affected > 0
    and rollups_cleared_at is null;

-- +goose Down
drop index if exists compliance_requests_rollups_waiting;
alter table compliance_requests
  drop constraint if exists compliance_requests_rollups_cleared_check,
  drop column if exists rollups_cleared_at;
