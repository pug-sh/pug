-- name: ListAnnotations :many
-- A note spans at most 24 hours (the table's check), so one that reaches the
-- window starts at most 24 hours before it, which bounds the scan from below.
select a.id, a.start_time, a.end_time, a.text, a.origin, a.burst, a.emoji, a.category, a.uri, a.create_time, a.update_time,
  coalesce(nullif(c.display_name, ''), split_part(c.email, '@', 1), '')::text as author_display_name
from annotations a
left join customers c on c.id = a.author_id
where a.project_id = @project_id
  and a.delete_time is null
  and a.start_time < @end_time
  and a.start_time >= (@start_time::timestamptz) - interval '24 hours'
  and coalesce(a.end_time, a.start_time) >= @start_time
  and (a.start_time, a.id) > (@after_start_time::timestamptz, @after_id::char(20))
order by a.start_time, a.id
limit @row_limit;

-- name: GetAnnotation :one
select a.id, a.start_time, a.end_time, a.text, a.origin, a.burst, a.emoji, a.category, a.uri, a.create_time, a.update_time,
  coalesce(nullif(c.display_name, ''), split_part(c.email, '@', 1), '')::text as author_display_name
from annotations a
left join customers c on c.id = a.author_id
where a.project_id = @project_id and a.id = @id and a.delete_time is null;

-- name: GetLiveBurstAnnotation :one
select id, start_time, end_time, new_since_time, burst
from annotations
where project_id = @project_id
  and origin = 'ORIGIN_BURST'
  and setup_key = @setup_key::text
  and end_time >= @ended_after
  and new_since_time >= @new_since_after
order by end_time desc
limit 1;

-- name: ListBurstAnnotationSpans :many
select setup_key::text as setup_key, start_time, end_time
from annotations
where project_id = @project_id
  and origin = 'ORIGIN_BURST'
  and delete_time is null
  and setup_key = any(@setup_keys::text[])
  and end_time >= @start_time
  and start_time < @end_time;
