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

-- name: StartEndpointCheck :one
-- Lets one caller call the endpoint. No row if somebody did within the last 5 seconds, or if the project has no such endpoint.
update endpoints
set check_time = now()
where project_id = @project_id and id = @id and (check_time is null or check_time < now() - interval '5 seconds')
returning *;

-- name: SetEndpointCheck :one
-- Notes what the call that began at check_time found: a problem, or '' for the right answer. No row if another has begun
-- since, whose answer is the newer.
update endpoints
set problem = @problem::text,
  problem_time = case when @problem::text <> '' then coalesce(problem_time, now()) end,
  problem_count = case when @problem::text <> '' then problem_count + 1 else 0 end,
  answer_time = case when @problem::text <> '' then answer_time else now() end,
  proxy = coalesce(nullif(@proxy::text, ''), proxy)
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
where project_id = @project_id and kind = 'proxy' and address = @address
  and (event_time is null or event_time < now() - interval '1 minute');
