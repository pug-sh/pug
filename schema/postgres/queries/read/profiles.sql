-- name: GetProfileByIDAndProjectID :one
select * from profiles
where id = @id and project_id = @project_id and deletion_time is null;

-- name: GetProfileByProjectAndExternalID :one
select * from profiles
where project_id = @project_id and external_id = @external_id::text and deletion_time is null limit 1;

-- name: ListProfilesOfPeople :many
-- The profiles of people named by profile id or by external id.
select * from profiles
where project_id = any(@project_ids::char(20)[])
  and (id = any(@ids::char(20)[]) or external_id = any(@external_ids::text[]))
  and deletion_time is null;

-- name: GetProfilesByProjectID :many
select * from profiles
where project_id = @project_id
  and deletion_time is null
  and (
    @has_cursor::bool = false
    or create_time < @cursor_time
    or (create_time = @cursor_time and id < @cursor_id)
  )
order by create_time desc, id desc
limit @page_size;
