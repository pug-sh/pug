-- name: CreateProject :one
-- The project row only. Its starter public key is a second statement
-- (CreateApiKey), which projects.CreateProjectInTx runs in the same transaction
-- so a project can never commit without one. A project never gets a private key
-- implicitly; those are created explicitly via CreateApiKey.
insert into projects (display_name, id, org_id, reporting_timezone)
values (@display_name, @id, @org_id, @reporting_timezone)
returning *;

-- name: CreateProjectAsAdmin :one
-- CreateProject plus the admin guard. Returns no row for a non-admin, which
-- leaves the caller's transaction without a project, so the starter key insert
-- that follows never runs either.
with check_admin as (
  select 1 from org_members
  where org_id = @org_id and customer_id = @customer_id and role = 'ORG_ROLE_ADMIN'
)
insert into projects (display_name, id, org_id, reporting_timezone)
select @display_name, @id, @org_id, @reporting_timezone
where exists (select 1 from check_admin)
returning *;

-- name: GetProjectByIDForUpdate :one
-- The delete request's lock. FOR UPDATE, unlike the hide's own row lock, also
-- holds off inserts that reference the project until the request commits.
select * from projects
where org_id = @org_id and id = @id and deletion_time is null
for update;

-- name: GetAnyProjectByIDForUpdate :one
-- The operator's lock: by id alone, hidden projects included.
select * from projects
where id = @id
for update;

-- name: CreateProjectDeletion :exec
insert into project_deletions (display_name, org_id, project_id, requested_by, status)
values (@display_name, @org_id, @project_id, @requested_by, 'pending');

-- name: CreateOrphanProjectDeletion :execrows
-- For an id with no projects row. No org, so the job skips its usage count.
insert into project_deletions (project_id, requested_by, status)
values (@project_id, @requested_by, 'pending')
on conflict (project_id) do nothing;

-- name: DeleteApiKeysByProjectID :many
delete from api_keys where project_id = @project_id returning token;

-- name: DeleteDashboardSharesByProjectID :exec
delete from dashboard_shares where project_id = @project_id;

-- name: DeleteInsightSharesByProjectID :exec
delete from insight_shares where project_id = @project_id;

-- name: DeleteCampaignsByProjectID :exec
delete from campaigns where project_id = @project_id;

-- name: HideProject :exec
update projects
set deletion_time = now(), fcm_service_json = null
where id = @id;

-- name: UpdateFCMServiceJSON :one
update projects
set fcm_service_json = @fcm_service_json
where org_id = @org_id and id = @id and deletion_time is null
returning *;

-- name: UpdateProjectMeta :one
-- Partial update: a NULL param leaves the column unchanged, so callers can update
-- display_name, reporting_timezone, default_theme and the recording settings
-- independently. UpdateMeta sends the recording_* params all together or not at
-- all, and a present false or 0 is written; it leaves out only the cap of a project
-- that has none (recording_capped false), and the stored one then means nothing. A
-- present empty string is written (an empty default_theme clears the default;
-- UpdateMeta sends UTC as Etc/UTC, never an empty reporting_timezone), unlike an
-- omitted NULL.
update projects
set display_name              = coalesce(sqlc.narg('display_name'), display_name),
    reporting_timezone        = coalesce(sqlc.narg('reporting_timezone'), reporting_timezone),
    default_theme             = coalesce(sqlc.narg('default_theme'), default_theme),
    recording_enabled         = coalesce(sqlc.narg('recording_enabled'), recording_enabled),
    recording_capped          = coalesce(sqlc.narg('recording_capped'), recording_capped),
    recording_share           = coalesce(sqlc.narg('recording_share'), recording_share),
    recording_min_duration_ms = coalesce(sqlc.narg('recording_min_duration_ms'), recording_min_duration_ms),
    recording_monthly_cap     = coalesce(sqlc.narg('recording_monthly_cap'), recording_monthly_cap),
    recording_mask_all_text   = coalesce(sqlc.narg('recording_mask_all_text'), recording_mask_all_text),
    recording_triggers        = coalesce(sqlc.narg('recording_triggers'), recording_triggers)
where org_id = @org_id and id = @id and deletion_time is null
returning *;
