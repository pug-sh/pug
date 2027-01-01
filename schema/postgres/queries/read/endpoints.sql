-- name: ListEndpoints :many
select * from endpoints
where project_id = @project_id
order by address, id;

-- name: GetEndpoint :one
select * from endpoints
where project_id = @project_id and id = @id;

-- name: RoomForEndpoint :one
-- Whether the project has the address already, and how many of the kind it has.
select count(*) as entered, count(*) filter (where address = @address::text) > 0 as taken
from endpoints
where project_id = @project_id and kind = @kind;

-- name: RoomForName :one
-- Whether the project has the name already, and how many other names the live projects of its org have. One that two of them
-- have counts once.
select count(distinct e.address) filter (where e.address <> @name::text) as entered,
  count(*) filter (where e.address = @name::text and e.project_id = @project_id) > 0 as taken
from endpoints e
join projects p on p.id = e.project_id
where e.kind = 'name' and p.org_id = @org_id and p.deletion_time is null;

-- name: OrgHasNames :one
-- Whether a live project of the org has a name.
select exists (
  select 1
  from endpoints e
  join projects p on p.id = e.project_id
  where e.kind = 'name' and p.org_id = @org_id and p.deletion_time is null
);

-- name: ListDueEndpoints :many
-- The endpoints of live projects that a pass has to check, the longest waiting first, and names only with names. A pass every
-- five minutes checks each one, since the last check is then at least four minutes old. One that has failed for a day is
-- checked every hour, and after 30 days once a day, unless it waits for what only pug or Cloudflare can do.
select e.id, e.project_id, p.org_id
from endpoints e
join projects p on p.id = e.project_id
where (e.kind = 'proxy' or @names::boolean) and p.deletion_time is null
  and (e.check_time is null or e.check_time < now() - case
    when e.problem_time is null or e.problem_time > now() - interval '1 day' or e.problem in ('certificate', 'internal')
      then interval '4 minutes'
    when e.problem_time > now() - interval '30 days' then interval '59 minutes'
    else interval '1 day' end)
order by e.check_time nulls first, e.id;

-- name: ListNamesToDrop :many
-- The names that Cloudflare has to delete unless a project needs them, the longest waiting first. Each try puts a name behind
-- the others, or a few that take all the time there is would keep them waiting in every pass.
select name from edge_names
where drop_time is not null
order by next_ask_time, drop_time, name;

-- name: ListEndpointRecipients :many
-- The people who can get an email about an endpoint: its project's admins, and whoever entered it while they are in the org.
select c.id as customer_id, c.email, (m.role = 'ORG_ROLE_ADMIN')::boolean as is_admin,
  coalesce(c.id = e.created_by, false)::boolean as entered_it, p.display_name as project_name, p.reporting_timezone
from endpoints e
join projects p on p.id = e.project_id
join org_members m on m.org_id = p.org_id
join customers c on c.id = m.customer_id
where e.id = @id and p.deletion_time is null and c.email_verified_at is not null
  and (m.role = 'ORG_ROLE_ADMIN' or c.id = e.created_by)
order by c.id;
