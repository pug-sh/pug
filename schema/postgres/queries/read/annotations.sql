-- name: ListAnnotations :many
-- annotations_project_span_idx finds the notes whose span overlaps the window.
select a.id, a.start_time, a.end_time, a.ongoing, a.text, a.origin, a.burst, a.details, a.emoji, a.category, a.uri, a.chart_query, a.client_host, a.uri_set_by_client, a.version, a.create_time, a.update_time,
  coalesce(nullif(c.display_name, ''), split_part(c.email, '@', 1), '')::text as author_display_name
from annotations a
left join customers c on c.id = a.author_id
where a.project_id = @project_id
  and a.delete_time is null
  and a.span && tstzrange(@start_time::timestamptz, @end_time::timestamptz, '[)')
  and (a.start_time, a.id) > (@after_start_time::timestamptz, @after_id::char(20))
order by a.start_time, a.id
limit @row_limit;

-- name: GetAnnotation :one
select a.id, a.start_time, a.end_time, a.ongoing, a.text, a.origin, a.burst, a.details, a.emoji, a.category, a.uri, a.chart_query, a.client_host, a.uri_set_by_client, a.version, a.create_time, a.update_time,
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

-- name: HasAnnotationChartQueryNaming :one
-- Whether one of a project's notes holds id in its chart query, matched as ClearAnnotationChartQueriesNaming clears it:
-- as a whole string value at any depth.
select exists (
  select 1 from annotations a, jsonb_path_query(a.chart_query, 'strict $.**') v
  where a.project_id = @project_id and a.chart_query is not null
    and jsonb_typeof(v) = 'string' and v #>> '{}' = @id::text) as named;

-- name: HasPugAnnotationStarting :one
-- Whether a note of an origin starts in a project at or after start_from and before start_before, dismissed or not.
select exists (
  select 1 from annotations
  where project_id = @project_id
    and origin = @origin
    and start_time >= @start_from
    and start_time < @start_before) as starting;

-- name: GetLivePugAnnotation :one
-- The latest note of an origin and key that ended at or after ended_after, and at or before ended_by
-- unless that is null, dismissed or not, through annotations_group_idx. A pass extends it, instead of
-- writing the episode again, if it is still at the version read.
select id, start_time, end_time, details, version
from annotations
where project_id = @project_id
  and origin = @origin
  and group_key = @group_key::text
  and end_time >= @ended_after
  and end_time <= coalesce(sqlc.narg('ended_by')::timestamptz, 'infinity')
order by end_time desc, id desc
limit 1;

-- name: ListLivePugAnnotations :many
-- GetLivePugAnnotation's note for every project that has one, in one read.
select distinct on (project_id) project_id, id, start_time, end_time, details, version
from annotations
where origin = @origin
  and group_key = @group_key::text
  and end_time >= @ended_after
order by project_id, end_time desc, id desc;

-- name: ListLivePugAnnotationsByKey :many
-- GetLivePugAnnotation's note for every key of an origin that has one, for each of project_ids, in one read.
-- project_ids are cast to the column's own type, or no index on it could find them.
select distinct on (project_id, group_key) project_id, group_key::text as group_key, id, start_time, end_time, details, version
from annotations
where project_id = any(@project_ids::char(20)[])
  and origin = @origin
  and group_key is not null
  and end_time >= @ended_after
order by project_id, group_key, end_time desc, id desc;

-- name: ListPugAnnotationsByKeys :many
-- A project's notes of an origin under any of group_keys, dismissed ones too, the earliest first.
select id, group_key::text as group_key, start_time, end_time, details, (delete_time is not null)::boolean as dismissed
from annotations
where project_id = @project_id
  and origin = @origin
  and group_key = any(@group_keys::text[])
order by start_time, id;

-- name: ListBurstAnnotations :many
-- The burst notes of every project, or of project_id alone, that ended at or after ended_after, but the dismissed ones.
select id, project_id, start_time, end_time, burst
from annotations
where origin = 'ORIGIN_BURST'
  and delete_time is null
  and end_time >= @ended_after
  and (sqlc.narg('project_id')::char(20) is null or project_id = sqlc.narg('project_id')::char(20))
order by project_id, start_time, id;

-- name: ListSourceAnnotationsWithoutUsual :many
-- Every project's traffic source notes, the latest first, that count who took a next step but not how many usually do in
-- as much time, but the dismissed ones.
select id, project_id, start_time, end_time, details, version
from annotations
where origin = 'ORIGIN_TRAFFIC_SOURCE'
  and delete_time is null
  and details->'outcome'->'nextStepVisitorCount' is not null
  and details->'outcome'->'usualNextStepVisitorsInSpan' is null
order by end_time desc, id desc;
