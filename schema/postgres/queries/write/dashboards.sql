-- name: CreateDashboard :one
insert into dashboards (description, display_name, id, project_id, default_time_range, default_granularity)
values (@description, @display_name, @id, @project_id, @default_time_range, @default_granularity)
returning *;

-- name: UpdateDashboard :one
update dashboards
set display_name        = @display_name,
    description         = coalesce(nullif(@description::text, ''), description),
    default_time_range  = @default_time_range,
    default_granularity = @default_granularity
where id = @id and project_id = @project_id
returning *;

-- name: DeleteDashboard :one
delete from dashboards
where id = @id and project_id = @project_id
returning *;

-- name: CreateDashboardTile :one
insert into dashboard_tiles (
  id, dashboard_id, kind, view_mode, display_name, description,
  insight_query, markdown_body, position,
  compare, thresholds, header, visualization, payload_hash
)
select @id, d.id, @kind, @view_mode, @display_name, @description,
       @insight_query, @markdown_body, @position,
       @compare, @thresholds, @header, @visualization, @payload_hash
from dashboards d
where d.id = @dashboard_id and d.project_id = @project_id
returning *;

-- name: UpsertDashboardTileUpdate :execrows
-- Full-replace update gated on payload_hash. If the stored hash matches the
-- caller's hash, zero rows are touched and update_time stays put. The columns are
-- compared too, since a tile saved as unreadable or changed by a patch has a hash
-- that isn't its content's (keepStored, patchTile.encode). A column left out of the
-- comparison loses its changes.
-- A tile that becomes another kind, such as a text that becomes a chart, gets a new
-- create_time: a project's first chart has its date from there (self_analytics.sql).
-- Existence / ownership is validated by the caller via the prior tile-id load; the
-- join onto dashboards is defense-in-depth.
update dashboard_tiles dt
set
  display_name  = @display_name,
  description   = @description,
  kind          = @kind,
  view_mode     = @view_mode,
  insight_query = @insight_query,
  markdown_body = @markdown_body,
  position      = @position,
  compare       = @compare,
  thresholds    = @thresholds,
  header        = @header,
  visualization = @visualization,
  payload_hash  = @payload_hash,
  create_time   = case when dt.kind = @kind then dt.create_time else now() end
from dashboards d
where dt.id = @id
  and dt.dashboard_id = @dashboard_id
  and d.id = dt.dashboard_id
  and d.project_id = @project_id
  and dt.payload_hash <> @payload_hash
  and (dt.display_name, dt.description, dt.kind, dt.view_mode, dt.insight_query, dt.markdown_body,
       dt.position, dt.compare, dt.thresholds, dt.header, dt.visualization)
      is distinct from
      (@display_name, @description, @kind, @view_mode, @insight_query, @markdown_body,
       @position, @compare, @thresholds, @header, @visualization);

-- name: DeleteDashboardTilesNotIn :execrows
-- Deletes every tile on the dashboard whose id is not in keep_ids. Used by
-- Upsert to remove tiles the client dropped from its draft.
delete from dashboard_tiles dt
using dashboards d
where dt.dashboard_id = @dashboard_id
  and d.id = dt.dashboard_id
  and d.project_id = @project_id
  and dt.id <> all(@keep_ids::char(20)[]);

-- name: UpsertDashboardShare :one
-- Sets whether a dashboard is shared and its link's password, each only when the
-- caller sends it. One statement does both, so a link that is made with a password
-- is never open without it. A null enabled or password_hash leaves the stored one,
-- and an empty password_hash takes the password away. The id and share_token are
-- used only on the first insert: a public link, and its password, survive sharing
-- being switched off and on.
insert into dashboard_shares (id, dashboard_id, project_id, share_token, enabled, password_hash)
select @id, d.id, d.project_id, @share_token,
       coalesce(sqlc.narg(enabled)::boolean, false), nullif(sqlc.narg(password_hash)::text, '')
from dashboards d
where d.id = @dashboard_id and d.project_id = @project_id
on conflict (dashboard_id)
do update set
  enabled = coalesce(sqlc.narg(enabled)::boolean, dashboard_shares.enabled),
  password_hash = case
    when sqlc.narg(password_hash)::text is null then dashboard_shares.password_hash
    else nullif(sqlc.narg(password_hash)::text, '')
  end
returning *;

-- name: UpsertDashboardMetadata :execrows
-- Full-replace metadata write gated on (tiles_changed OR metadata changed).
-- If neither, zero rows are touched and update_time stays put. If tiles_changed
-- is true but metadata is identical, the row is still UPDATEd (with the same
-- values) so the moddatetime trigger bumps dashboard.update_time.
update dashboards
set display_name        = @display_name,
    description         = @description,
    default_time_range  = @default_time_range,
    default_granularity = @default_granularity
where id = @id and project_id = @project_id
  and (
    @tiles_changed::bool
    or (display_name, description, default_time_range, default_granularity)
       is distinct from
       (@display_name::varchar(150), @description::text, @default_time_range::text, @default_granularity::text)
  );
