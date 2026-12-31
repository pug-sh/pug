-- name: LockProjectForSavedEvents :exec
-- Makes the project's other creates of a saved event wait for the transaction to end, so that two can't both find room for
-- one more. An insert that only references the project takes a weaker lock and goes on.
select 1 from projects
where id = @id
for no key update;

-- name: CreateSavedEvent :one
insert into saved_events (id, project_id, display_name, events)
values (@id, @project_id, @display_name, @events)
returning *;

-- name: UpdateSavedEvent :one
-- Keeps the name when display_name is empty, and the events unless set_events is true. The events parameter has no cast:
-- ::jsonb would type it by the global jsonb override, as a map.
update saved_events
set display_name = coalesce(nullif(@display_name::text, ''), display_name),
  events = case when @set_events::boolean then @events else events end,
  version = version + 1
where project_id = @project_id and id = @id and version = @version and delete_time is null
returning *;

-- name: DeleteSavedEvent :execrows
-- Its events go, since a filter can name a person. Its name stays, for whatever still uses it.
update saved_events
set delete_time = now(), events = '[]', version = version + 1
where project_id = @project_id and id = @id and version = @version and delete_time is null;

-- name: DropDeletedSavedEvents :exec
-- Drops the project's deleted saved events but the last ones, @keep of them, so that deleting can't fill the table.
delete from saved_events
where id in (
  select d.id from saved_events d
  where d.project_id = @project_id and d.delete_time is not null
  order by d.delete_time desc, d.id desc
  offset @keep::integer
);
