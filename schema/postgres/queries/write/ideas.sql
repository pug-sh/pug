-- name: LockProjectForIdeas :exec
-- Makes the project's other creates of an idea wait for the transaction to end, so that two can't both find room for one
-- more or miss each other's. An insert that only references the project takes a weaker lock and goes on.
select 1 from projects
where id = @id
for no key update;

-- name: CreateIdea :one
insert into ideas (id, project_id, event, outcome, tried_count, created_by)
values (@id, @project_id, @event, @outcome, @tried_count, @created_by)
returning *;

-- name: RestoreIdea :one
update ideas
set delete_time = null
where project_id = @project_id and id = @id
returning *;

-- name: RenameIdea :one
update ideas
set display_name = @display_name
where project_id = @project_id and id = @id and delete_time is null
returning *;

-- name: DeleteIdea :execrows
update ideas
set delete_time = now()
where project_id = @project_id and id = @id and delete_time is null;

-- name: LockIdeaTest :one
-- The test that a new one is about to replace. It stays as it is until the transaction ends.
select test, test_time from ideas
where project_id = @project_id and id = @id and delete_time is null
for update;

-- name: SaveIdeaTest :exec
update ideas
set test = @test, test_time = @test_time
where project_id = @project_id and id = @id;
