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
