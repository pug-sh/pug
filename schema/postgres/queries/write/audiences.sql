-- name: CreateAudience :one
insert into audiences (id, project_id, name, rule_set)
values (@id, @project_id, @name, @rule_set)
returning *;

-- name: UpdateAudience :one
update audiences
set name = @name, rule_set = @rule_set, revision = revision + 1
where project_id = @project_id and id = @id and revision = @revision
returning *;

-- name: DeleteAudience :execrows
delete from audiences
where project_id = @project_id and id = @id;
