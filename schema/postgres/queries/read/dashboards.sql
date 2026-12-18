-- name: GetDashboardByIDAndProjectID :one
select *
from dashboards
where id = @id and project_id = @project_id;

-- name: ListDashboardsByProjectID :many
select *
from dashboards
where project_id = @project_id
order by create_time asc;

-- name: ListDashboardTilesByProjectID :many
select dt.*
from dashboard_tiles dt
join dashboards d on d.id = dt.dashboard_id
where d.project_id = @project_id
order by dt.create_time asc;

-- name: ListDashboardTilesByDashboardIDAndProjectID :many
select dt.*
from dashboard_tiles dt
join dashboards d on d.id = dt.dashboard_id
where dt.dashboard_id = @dashboard_id and d.project_id = @project_id
order by dt.create_time asc;

-- name: ListInsightTilesByProjectIDs :many
-- What each insight tile (kind 1) of the projects asks, for `pug cron tiles`.
select
  d.project_id,
  p.reporting_timezone,
  d.default_time_range,
  dt.id,
  dt.compare,
  dt.insight_query
from dashboard_tiles dt
join dashboards d on d.id = dt.dashboard_id
join projects p on p.id = d.project_id
where d.project_id = any(@project_ids::text[]) and dt.kind = 1 and p.deletion_time is null
order by dt.id;

-- name: ListDashboardTileIDsByDashboardIDAndProjectID :many
-- ID-only variant used by Upsert to plan the reconcile without paying for the
-- full row payloads. The dashboard join enforces project ownership.
select dt.id
from dashboard_tiles dt
join dashboards d on d.id = dt.dashboard_id
where dt.dashboard_id = @dashboard_id and d.project_id = @project_id;

-- name: LockDashboardByIDAndProjectID :one
-- Acquires a row lock on the dashboard for the duration of the calling tx —
-- used by Upsert to serialize concurrent edits to the same dashboard so the
-- documented last-write-wins contract holds (two interleaved transactions
-- without the lock can both insert and commit their own tile, producing a
-- merge rather than one tile from one of the inputs).
select *
from dashboards
where id = @id and project_id = @project_id
for update;

-- name: ListDashboardTilesByDashboardID :many
select *
from dashboard_tiles
where dashboard_id = @dashboard_id
order by create_time asc;

-- name: GetDashboardShareByDashboardID :one
select *
from dashboard_shares
where dashboard_id = @dashboard_id;

-- name: ListEnabledDashboardSharesByProjectID :many
-- Batch-loads enabled shares for a project so List can populate share_id without
-- an N+1. Disabled shares are filtered out, so a returned row always means
-- "publicly shared" (upholds the DashboardWithTiles.Share invariant).
select *
from dashboard_shares
where project_id = @project_id and enabled = true;

-- name: GetEnabledDashboardShareByToken :one
-- The join skips a project being deleted, even a share created after its delete.
select s.*
from dashboard_shares s
join projects p on p.id = s.project_id
where s.share_token = @share_token and s.enabled = true and p.deletion_time is null;
