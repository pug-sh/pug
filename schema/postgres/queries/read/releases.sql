-- name: ListReleaseSites :many
-- The sites of every project, also of one that no longer counts on them: a site that turned PugBot away is left alone for all.
select * from release_sites where hostname = any(@hostnames::text[]);

-- name: ListPublicApiKeys :many
-- The keys a project's own sites can carry.
select id, project_id, token from api_keys
where project_id = any(@project_ids::text[]) and kind = 'public'
order by create_time, id;

-- name: ListSeenReleases :many
-- Each version of one of a project's sites or apps that was still seen at or after seen_since, new or not.
select * from releases
where project_id = @project_id and kind = @kind and target = @target and last_seen_time >= @seen_since
order by seen_time, id;

-- name: ListNewReleases :many
-- Each new version of the projects' sites and apps first seen in [from_time, to_time).
select * from releases
where project_id = any(@project_ids::text[]) and after_time is not null and seen_time >= @from_time and seen_time < @to_time
order by seen_time, id;
