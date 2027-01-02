-- name: ListOpenProjectDeletions :many
-- Done rows stay listed while the purge job watches them for rows that came back.
select * from project_deletions
where status <> 'done' or done_at >= @watch_from
order by requested_at asc, project_id asc;

-- name: HasStalledProjectDeletions :one
-- Open a day after the request or the last round started: the pass is not
-- running, or keeps failing.
select exists (
  select 1 from project_deletions
  where status <> 'done'
    and coalesce(round_started_at, requested_at) < now() - interval '1 day'
);

-- name: ListKnownProjects :many
-- Which of these projects this database knows, with a row each for the projects row and the
-- deletion. Only a deletion makes one deleted: no row at all can mean the wrong database.
select id::text as id, false as deleted from projects where id = any(@project_ids::char(20)[])
union all
select project_id::text as id, true as deleted from project_deletions where project_id = any(@project_ids::char(20)[]);
