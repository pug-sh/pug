-- name: GetProjectsByOrgID :many
select * from projects
where org_id = @org_id and deletion_time is null
order by create_time asc, id asc;

-- name: GetProjectByID :one
select * from projects where id = @id and deletion_time is null;

-- name: GetProjectReportingTimezoneByID :one
select reporting_timezone from projects where id = @id and deletion_time is null;

-- name: GetProjectByIDAndOrgMember :one
select p.*
from projects p
join org_members om on om.org_id = p.org_id
where p.id = @id and om.customer_id = @customer_id and p.deletion_time is null;

-- name: GetProjectByPrivateApiKey :one
-- @token is the sha256 hex of the presented prv_ key: private keys are stored
-- hashed, so the caller hashes before looking up (see core/projects.hashKey).
select p.*
from projects p
join api_keys k on k.project_id = p.id
where k.token = @token and k.kind = 'private' and p.deletion_time is null;

-- name: GetProjectByPublicApiKey :one
-- @token is the pub_ key itself: public keys are stored plaintext.
select p.*
from projects p
join api_keys k on k.project_id = p.id
where k.token = @token and k.kind = 'public' and p.deletion_time is null;

-- name: ListLiveProjects :many
-- Every project retention cuts, with the org whose length it follows.
select id, org_id from projects where deletion_time is null order by id;

-- name: ListReleaseProjects :many
-- Every project the releases job looks at. It leaves out a demo that is still
-- being built, since a look at its app now would make the build's looks at past
-- days come too late. Only until such a demo is finished does its history start
-- before its project was created.
select p.id
from projects p
where p.deletion_time is null
  and not exists (
    select 1 from cron_state c
    where c.task = 'demo.start.' || p.id and c.last_run_at < p.create_time
  )
order by p.id;

-- name: ListLiveProjectTimezones :many
-- Every project the notes pass judges, with the zone its days are in and when
-- it was created.
select id, reporting_timezone, create_time from projects where deletion_time is null order by id;

-- name: GetProjectsWithOrgByCustomerID :many
-- Every live project in every org the customer belongs to, with any role.
select
  o.display_name as org_display_name,
  p.display_name,
  p.id,
  p.org_id,
  p.reporting_timezone
from projects p
join orgs o on o.id = p.org_id
join org_members om on om.org_id = p.org_id
where om.customer_id = @customer_id
  and p.deletion_time is null
order by o.create_time asc, o.id asc, p.create_time asc, p.id asc;
