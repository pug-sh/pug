-- name: ListIdeas :many
-- Newest first. The deleted ones too when with_deleted is true.
select * from ideas
where project_id = @project_id and (delete_time is null or @with_deleted::boolean)
order by create_time desc, id desc;

-- name: GetIdea :one
select * from ideas
where project_id = @project_id and id = @id and delete_time is null;
