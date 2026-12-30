-- name: CreateSelfAnalyticsEvents :exec
-- Stores events for the job to send. An empty one becomes a mark at once, as if it had been sent. One that waits already stays
-- as it is, and so does the mark of one that was sent.
insert into self_analytics_events (project_id, kind, key, customer_id, event, sent_time)
select @project_id::text, e.kind, e.key, e.customer_id, nullif(e.event, '')::jsonb, case when e.event = '' then now() end
from (
  select unnest(@kinds::text[]) as kind, unnest(@keys::text[]) as key, unnest(@customer_ids::text[]) as customer_id, unnest(@events::text[]) as event
) e
on conflict do nothing;

-- name: EmptySelfAnalyticsEventsOfOptedOut :exec
-- Turns what waits about whoever has opted out since into marks, also if they are in again by now.
update self_analytics_events e set event = null, sent_time = now()
from customers c
where e.project_id = @project_id and e.sent_time is null and c.id = e.customer_id
  and (c.analytics_opt_out_time is not null or e.create_time < c.analytics_opt_in_time);

-- name: MarkSelfAnalyticsEventsSent :exec
update self_analytics_events set event = null, sent_time = now()
where project_id = @project_id and sent_time is null
  and (kind, key) in (select unnest(@kinds::text[]), unnest(@keys::text[]));

-- name: SaveSelfAnalyticsSubscription :exec
insert into self_analytics_subscriptions (project_id, subscription_id, status, plan_slug, current_period_start)
values (@project_id, @subscription_id, @status, @plan_slug, @current_period_start)
on conflict (project_id, subscription_id) do update set
  status = excluded.status, plan_slug = excluded.plan_slug, current_period_start = excluded.current_period_start;

-- name: SaveSelfAnalyticsRoles :exec
-- Keeps the role that a look saw of each member, but not of one who has left since. If they are back already, that is another
-- membership, with a create_time and a role of its own.
insert into self_analytics_members (project_id, org_id, customer_id, role)
select @project_id::text, m.org_id, m.customer_id, s.role
from (
  select unnest(@org_ids::char(20)[]) as org_id, unnest(@customer_ids::char(20)[]) as customer_id,
    unnest(@create_times::timestamptz[]) as create_time, unnest(@roles::text[]) as role
) s
join org_members m on m.org_id = s.org_id and m.customer_id = s.customer_id and m.create_time = s.create_time
for key share of m
on conflict (org_id, customer_id, project_id) do update set role = excluded.role;
