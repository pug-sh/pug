-- name: LockProjectForInsightShares :exec
-- Makes the project's other creates of a link wait for the transaction to end, so that two can't both find room for one
-- more. An insert that only references the project takes a weaker lock and goes on.
select 1 from projects
where id = @id
for no key update;

-- name: CreateInsightShare :exec
insert into insight_shares (id, project_id, share_token, display_name, insight_query, view_mode, visualization, granularity,
  rolling_range, range_from, range_to, allow_date_changes, password_hash, created_by)
values (@id, @project_id, @share_token, @display_name, @insight_query, @view_mode, @visualization, @granularity,
  @rolling_range, @range_from, @range_to, @allow_date_changes, @password_hash, @created_by);

-- name: UpdateInsightShare :execrows
-- A null parameter leaves what is stored, and an empty password_hash takes the password away.
update insight_shares
set display_name = coalesce(sqlc.narg('display_name'), display_name),
  allow_date_changes = coalesce(sqlc.narg('allow_date_changes'), allow_date_changes),
  password_hash = case when sqlc.narg('password_hash')::text is null then password_hash
    else nullif(sqlc.narg('password_hash')::text, '') end
where project_id = @project_id and id = @id;

-- name: DeleteInsightShare :execrows
delete from insight_shares
where project_id = @project_id and id = @id;
