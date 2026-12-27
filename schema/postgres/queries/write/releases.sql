-- name: SaveReleaseSite :exec
-- Writes nothing for a project that is gone.
insert into release_sites (project_id, hostname, look_time, key_found_time, found_key_id, read_time, read_version, turned_away_time)
select p.id, @hostname, @look_time, sqlc.narg('key_found_time'), sqlc.narg('found_key_id'), sqlc.narg('read_time'), @read_version, sqlc.narg('turned_away_time')
from projects p where p.id = @project_id
on conflict (project_id, hostname) do update set
  look_time = excluded.look_time,
  key_found_time = excluded.key_found_time,
  found_key_id = excluded.found_key_id,
  read_time = excluded.read_time,
  read_version = excluded.read_version,
  turned_away_time = excluded.turned_away_time;

-- name: LockAppReleases :exec
-- Serializes the versions stored of a project's app on one platform, for the rest of the transaction. It takes the two-int
-- form, as LockBurstSetup does, under the class 1886742323 ("pug3"), which is used for nothing else.
select pg_advisory_xact_lock(1886742323, hashtext(@project_id::text || ':' || @platform::text));

-- name: CreateRelease :exec
-- Writes nothing for a project that is gone.
insert into releases (id, project_id, kind, target, version, files, after_time, seen_time, last_seen_time, adopted_time, visitor_count,
  platform_visitor_count)
select @id, p.id, @kind, @target, @version, @files::text[], sqlc.narg('after_time'), @seen_time, @last_seen_time, sqlc.narg('adopted_time'),
  sqlc.narg('visitor_count'), sqlc.narg('platform_visitor_count')
from projects p where p.id = @project_id;

-- name: SeeReleaseAgain :exec
-- Counts that aren't given stay, and so does an adopted_time that is there.
update releases set
  last_seen_time = @last_seen_time,
  adopted_time = coalesce(adopted_time, sqlc.narg('adopted_time')),
  visitor_count = coalesce(sqlc.narg('visitor_count'), visitor_count),
  platform_visitor_count = coalesce(sqlc.narg('platform_visitor_count'), platform_visitor_count)
where id = @id;
