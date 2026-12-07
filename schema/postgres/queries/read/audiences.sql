-- name: GetAudience :one
select * from audiences
where project_id = @project_id and id = @id;

-- name: ListAudiences :many
select * from audiences
where project_id = @project_id
  and id > @after_id::char(20)
order by id
limit @row_limit;
