-- name: LockProjectForEndpoints :exec
-- Makes the project's other creates and deletes of an endpoint wait for the transaction to end, so that two can't both find
-- room for one more, and the project's row has them all.
select 1 from projects
where id = @id
for no key update;

-- name: LockNames :exec
-- Makes other creates of a name in the org wait for the transaction to end, so that two of its projects can't both find room
-- for one more. The project has to be locked before.
select pg_advisory_xact_lock(hashtext('endpoint_names:' || org_id))
from projects
where id = @project_id;

-- name: CreateEndpoint :one
insert into endpoints (id, project_id, kind, address, target, created_by)
values (@id, @project_id, @kind, @address, @target, @created_by)
returning *;

-- name: DeleteEndpoint :one
delete from endpoints
where project_id = @project_id and id = @id
returning *;

-- name: SetProjectEndpoints :exec
update projects
set proxies = array(select e.address from endpoints e where e.project_id = projects.id and e.kind = 'proxy' order by e.address),
  names = array(select e.address from endpoints e where e.project_id = projects.id and e.kind = 'name' order by e.address)
where projects.id = @id;

-- name: StartEndpointCheck :one
-- Lets one caller call the endpoint. No row if somebody did within the last 5 seconds, or if the project has no such endpoint.
update endpoints
set check_time = now()
where project_id = @project_id and id = @id and (check_time is null or check_time < now() - interval '5 seconds')
returning *;

-- name: SetEndpointCheck :one
-- Notes what the check that began at check_time found: a problem, or an empty one for the right answer. No row if another
-- has begun since, whose answer is the newer.
update endpoints
set problem = @problem::text,
  problem_time = case when @problem::text <> '' then coalesce(problem_time, now()) end,
  problem_count = case when @problem::text <> '' then problem_count + 1 else 0 end,
  answer_time = case when @problem::text <> '' then answer_time else now() end,
  proxy = coalesce(nullif(@proxy::text, ''), proxy),
  found_target = @found_target
where project_id = @project_id and id = @id and check_time = @check_time
returning *;

-- name: SetEndpointTold :exec
-- Notes what people last heard about the endpoint, whether some of them may not have heard it yet, and when they last heard
-- that it had stopped.
update endpoints
set told = @told, telling = @telling, stop_told_time = @stop_told_time
where id = @id;

-- name: SetEndpointSeen :execrows
-- Notes that customer_id saw in Settings that the endpoint works. Only whoever entered it waits for an email about that, and
-- only the first time.
update endpoints
set told = 'works', telling = false
where id = @id and created_by = @customer_id::text and (told = '' or told = 'works' and telling and stop_told_time is null);

-- name: SetEndpointEvent :exec
-- Writes at most once a minute, however many servers see its events.
update endpoints
set event_time = now(), proxy = coalesce(nullif(@proxy::text, ''), proxy)
where project_id = @project_id and address = @address
  and (event_time is null or event_time < now() - interval '1 minute');

-- name: TakeEdgeName :exec
-- Notes that the record of an endpoint's name leads to its target, which says whose the name is now, and that the name is
-- needed. It waits while pug drops the name, and does nothing for an endpoint that somebody deletes meanwhile. When all of
-- that is noted already, it waits for nobody.
insert into edge_names (name, target)
select e.address, e.target from endpoints e
where e.id = @id and not exists (
  select 1 from edge_names n where n.name = e.address and n.target = e.target and n.drop_time is null
)
for key share
on conflict (name) do update
set target = excluded.target, drop_time = null;

-- name: MarkEdgeName :exec
-- Notes that somebody deleted the name, if its record led to target.
update edge_names
set drop_time = now()
where name = @name and target = @target;

-- name: HoldEdgeName :execrows
-- Makes whoever drops the name wait for the transaction to end. No row while somebody else holds it, once it is dropped, and
-- when the name's record leads to another target by now.
select 1 from edge_names
where name = @name and target = @target
for update skip locked;

-- name: DropEdgeName :execrows
-- Forgets a name that somebody deleted, unless a live project has it with the target to which its record led. Until the
-- transaction ends, a check that takes the name again waits.
delete from edge_names n
where n.name = @name and n.drop_time is not null and not exists (
  select 1 from endpoints e
  join projects p on p.id = e.project_id
  where e.kind = 'name' and e.address = n.name and e.target = n.target and p.deletion_time is null
);
