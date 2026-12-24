-- name: LockProjectForGoals :exec
-- Makes the project's other creates of a goal wait for the transaction to end, so that two can't both find room for one
-- more. An insert that only references the project takes a weaker lock and goes on.
select 1 from projects
where id = @id
for no key update;

-- name: CreateGoal :one
insert into goals (id, project_id, display_name, event)
values (@id, @project_id, @display_name, @event)
returning *;

-- name: UpdateGoal :one
-- Keeps the name when display_name is empty, and the event unless set_event is true. The event parameter has no cast:
-- ::jsonb would type it by the global jsonb override, as a map.
update goals
set display_name = coalesce(nullif(@display_name::text, ''), display_name),
  event = case when @set_event::boolean then @event else event end,
  version = version + 1
where project_id = @project_id and id = @id and version = @version
returning *;

-- name: DeleteGoal :execrows
delete from goals
where project_id = @project_id and id = @id and version = @version;
