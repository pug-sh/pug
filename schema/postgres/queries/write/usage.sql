-- name: UpsertUsageDaily :batchexec
-- The org comes from a live project row, so a cell whose project is being
-- deleted or gone writes nothing, and its stored days stay as they were.
-- A null recording count was not read, and keeps the stored one.
-- Gated on a changed count so a finished day inside the rescan window is not
-- rewritten every tick.
insert into usage_daily (day, event_count, org_id, project_id, web_recording_count, app_recording_count)
select @day, @event_count, p.org_id, @project_id,
       coalesce(sqlc.narg('web_recording_count')::bigint, d.web_recording_count, 0),
       coalesce(sqlc.narg('app_recording_count')::bigint, d.app_recording_count, 0)
from projects p
left join usage_daily d on d.project_id = p.id and d.day = @day
where p.id = @project_id and p.deletion_time is null
on conflict (project_id, day) do update
set event_count = excluded.event_count,
    web_recording_count = excluded.web_recording_count,
    app_recording_count = excluded.app_recording_count,
    org_id = excluded.org_id,
    update_time = now()
where (usage_daily.event_count, usage_daily.web_recording_count, usage_daily.app_recording_count)
  is distinct from (excluded.event_count, excluded.web_recording_count, excluded.app_recording_count);

-- name: RefreshUsagePeriod :one
-- Summed on the write pool because the daily rows were written there moments
-- earlier. Deliberately NOT gated on a changed count, unlike UpsertUsageDaily:
-- usage_computed_at has to advance every tick, idle org or not.
insert into usage_periods (event_count, org_id, period_end, period_start, usage_computed_at,
                           web_recording_count, app_recording_count)
select coalesce(sum(d.event_count), 0)::bigint, @org_id, @period_end, @period_start, now(),
       coalesce(sum(d.web_recording_count), 0)::bigint, coalesce(sum(d.app_recording_count), 0)::bigint
from usage_daily d
where d.org_id = @org_id and d.day >= @from_day and d.day < @to_day
on conflict (org_id, period_start) do update
set event_count = excluded.event_count,
    web_recording_count = excluded.web_recording_count,
    app_recording_count = excluded.app_recording_count,
    period_end = excluded.period_end,
    usage_computed_at = now()
returning event_count;

-- name: DeleteUnmeteredUsageDaily :execrows
-- Cells the recompute no longer sees at all: their events were deleted (GDPR
-- erasure, a dropped partition). Upserting only what ClickHouse returned would
-- leave the old count standing forever.
--
-- Uncorrelated on purpose. A `not exists` referencing d re-runs the unnest join
-- per candidate row, and unnest estimates 100 rows whatever the array holds, so
-- the planner picks a join filter and the cost becomes days x projects^2: tens
-- of seconds and gigabytes of temp spill once a full recompute widens the window
-- to a month. The arrays never contain NULL, so `not in` is exact here, and an
-- empty one still means "delete the whole window" exactly as before.
--
-- Live projects only: a deleted project's days are the org's record, kept after
-- its events are erased.
delete from usage_daily d
where d.day >= @from_day and d.day < @to_day
  and d.project_id in (select id from projects where deletion_time is null)
  and (d.project_id::text, d.day) not in (
    select p.project_id, k.day
    from unnest(@project_ids::text[]) with ordinality as p(project_id, n)
    join unnest(@days::date[]) with ordinality as k(day, n) on p.n = k.n
  );

-- name: PruneUsageDaily :execrows
delete from usage_daily where day < @older_than;

-- name: FreezeUsageDaily :exec
-- The purge job's last count of a project being deleted, which UpsertUsageDaily
-- skips. The org comes from the deletion row.
insert into usage_daily (day, event_count, org_id, project_id, web_recording_count, app_recording_count)
select unnest(@days::date[]), unnest(@event_counts::bigint[]), @org_id::text, @project_id::text,
       unnest(@web_recording_counts::bigint[]), unnest(@app_recording_counts::bigint[])
on conflict (project_id, day) do update
set event_count = excluded.event_count,
    web_recording_count = excluded.web_recording_count,
    app_recording_count = excluded.app_recording_count,
    update_time = now()
where (usage_daily.event_count, usage_daily.web_recording_count, usage_daily.app_recording_count)
  is distinct from (excluded.event_count, excluded.web_recording_count, excluded.app_recording_count);
