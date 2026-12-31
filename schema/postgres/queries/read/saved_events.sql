-- name: ListSavedEvents :many
select * from saved_events
where project_id = @project_id and (@show_deleted::boolean or delete_time is null)
order by delete_time is not null, lower(display_name), id;

-- name: SavedEventName :one
select display_name from saved_events
where project_id = @project_id and id = @id and delete_time is null;

-- name: RoomForSavedEvent :one
-- Whether one of the project's saved events has the name, and how many there are.
select count(*) as saved, count(*) filter (where lower(display_name) = lower(@display_name::text)) > 0 as name_taken
from saved_events
where project_id = @project_id and delete_time is null;

-- name: SavedEventsByID :many
-- Those of the ids that the project has, the deleted ones too.
select * from saved_events
where project_id = @project_id and id = any(@ids::text[]);

-- name: SavedEventUses :many
-- How many of the project's dashboard tiles and chart links each saved event is in. One that has it twice counts once.
select kind::text as kind, count(*) filter (where tile) as tiles, count(*) filter (where not tile) as links
from (
  select distinct dt.id, true as tile, k #>> '{}' as kind
  from dashboards d
  join dashboard_tiles dt on dt.dashboard_id = d.id
  cross join jsonb_path_query(dt.insight_query, 'lax $.events[*].event.kind') k
  where d.project_id = @project_id
  union all
  select distinct s.id, false, k #>> '{}'
  from insight_shares s
  cross join jsonb_path_query(s.insight_query, 'lax $.events[*].event.kind') k
  where s.project_id = @project_id
) uses
where kind like '@%'
group by kind;
