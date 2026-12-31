-- name: LockProjectForEndpoints :exec
-- Makes the project's other creates and deletes of an endpoint wait for the transaction to end, so that two can't both find
-- room for one more, and projects.proxies has them all.
select 1 from projects
where id = @id
for no key update;

-- name: CreateEndpoint :one
insert into endpoints (id, project_id, kind, address, created_by)
values (@id, @project_id, @kind, @address, @created_by)
returning *;

-- name: DeleteEndpoint :execrows
delete from endpoints
where project_id = @project_id and id = @id;

-- name: SetProjectProxies :exec
update projects
set proxies = array(select e.address from endpoints e where e.project_id = projects.id and e.kind = 'proxy' order by e.address)
where projects.id = @id;

-- name: SetEndpointEvent :exec
-- Writes at most once a minute, however many servers see its events.
update endpoints
set event_time = now(), proxy = coalesce(nullif(@proxy::text, ''), proxy)
where project_id = @project_id and kind = 'proxy' and address = @address
  and (event_time is null or event_time < now() - interval '1 minute');
