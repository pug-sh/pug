-- name: ListGoals :many
select * from goals
where project_id = @project_id
order by create_time, id;

-- name: GoalExists :one
select exists (select 1 from goals where project_id = @project_id and id = @id);
