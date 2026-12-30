-- name: ListInsightShares :many
-- Newest first, each with the name of whoever made it, as on a chart note.
select sqlc.embed(s), coalesce(nullif(c.display_name, ''), split_part(c.email, '@', 1), '')::text as creator_display_name
from insight_shares s
left join customers c on c.id = s.created_by
where s.project_id = @project_id
order by s.create_time desc, s.id desc;

-- name: GetInsightShare :one
select sqlc.embed(s), coalesce(nullif(c.display_name, ''), split_part(c.email, '@', 1), '')::text as creator_display_name
from insight_shares s
left join customers c on c.id = s.created_by
where s.project_id = @project_id and s.id = @id;

-- name: CountInsightShares :one
select count(*) from insight_shares
where project_id = @project_id;

-- name: GetInsightShareByToken :one
-- The link that a token belongs to, with its project's time zone. A project that is being deleted has none.
select sqlc.embed(s), p.reporting_timezone
from insight_shares s
join projects p on p.id = s.project_id
where s.share_token = @share_token and p.deletion_time is null;
