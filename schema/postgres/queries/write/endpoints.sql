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
-- Notes what the check that began at check_time found: a problem, or an empty one for the right answer. With fails_anew the
-- problem has nothing to do with those before, and counts from now on. No row if another check has begun since, whose answer
-- is the newer.
update endpoints
set problem = @problem::text,
  problem_time = case when @problem::text = '' then null when @fails_anew::boolean then now() else coalesce(problem_time, now()) end,
  problem_count = case when @problem::text = '' then 0 when @fails_anew::boolean then 1 else problem_count + 1 end,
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

-- name: TakeEdgeName :execrows
-- Notes that the record of an endpoint's name leads to its target, which says whose the name is now, and that the name is
-- needed. Without record_right pug can't see the record, and takes only a name whose record led there when pug last saw it. No
-- row for an endpoint that somebody deletes meanwhile, alone or with its project, and while Cloudflare may be deleting the
-- name.
insert into edge_names (name, target)
select e.address, e.target from endpoints e
join projects p on p.id = e.project_id
where e.id = @id and p.deletion_time is null
  and (@record_right::boolean or exists (select 1 from edge_names n where n.name = e.address and n.target = e.target))
for key share
on conflict (name) do update
set target = excluded.target, drop_time = null
where edge_names.drop_time is null or edge_names.next_ask_time <= now();

-- name: MarkEdgeName :exec
-- Notes that somebody deleted the name, or that pug gives it up, if its record led to target.
update edge_names
set drop_time = now()
where name = @name and target = @target;

-- name: MarkEdgeNamesByProjectID :exec
-- Notes that the project's names are deleted with it. Two projects that have the same names, and are deleted at once, lock
-- them in the same order.
update edge_names
set drop_time = now()
where name in (
  select n.name from edge_names n
  join endpoints e on e.kind = 'name' and e.address = n.name and e.target = n.target
  where e.project_id = @project_id
  order by n.name
  for update of n
);

-- name: StartEdgeNameSetup :execrows
-- Lets one caller have Cloudflare set the name up. No row if pug asked Cloudflare anything about it within the last 30 seconds,
-- and after Cloudflare has deleted it.
update edge_names
set next_ask_time = now() + interval '30 seconds'
where name = @name and next_ask_time <= now();

-- name: StartEdgeNameDrop :one
-- Lets one caller have Cloudflare delete a name that somebody deleted here, or that pug gave up, unless a live project needs it:
-- one that has it with the target to which its record led. Pug gives a name up when its record is wrong, it has failed since
-- given_up_since, and no event has come by it after that. No row either if pug asked Cloudflare anything about the name within
-- the last 30 seconds: that may have been to set it up, and Cloudflare may still be at it.
update edge_names n
set next_ask_time = now() + interval '30 seconds'
where n.name = @name and n.drop_time is not null and n.next_ask_time <= now() and not exists (
  select 1 from endpoints e
  join projects p on p.id = e.project_id
  where e.kind = 'name' and e.address = n.name and e.target = n.target and p.deletion_time is null
    and not (e.problem in ('no_record', 'other_target') and e.problem_time <= @given_up_since
      and (e.event_time is null or e.event_time <= @given_up_since))
)
returning n.next_ask_time;

-- name: DeleteEdgeName :exec
-- Forgets a name that Cloudflare has deleted. If that took so long that a project has the name again, or that somebody else has
-- asked Cloudflare about it since, it stays.
delete from edge_names
where name = @name and drop_time is not null and next_ask_time = @next_ask_time;
