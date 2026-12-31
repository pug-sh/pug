-- name: ListEndpoints :many
select * from endpoints
where project_id = @project_id
order by address, id;

-- name: GetEndpoint :one
select * from endpoints
where project_id = @project_id and id = @id;

-- name: RoomForEndpoint :one
-- Whether the project has the address already, and how many of the kind it has.
select count(*) as entered, count(*) filter (where address = @address::text) > 0 as taken
from endpoints
where project_id = @project_id and kind = @kind;
