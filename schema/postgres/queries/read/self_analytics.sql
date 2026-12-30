-- name: ListToldPersons :many
-- Whom events are told of: each of the customers, and for each of the organizations the admin who has been in it the longest,
-- so whoever signed up with it, unless they left or are no admin now. This is the one place that leaves somebody out, for the
-- job and for live events alike. The demo's accounts, whose emails the caller gives, aren't in the answer at all. Whoever opted
-- out is: nothing is sent about them, but the job marks what happened as told, so that opting in again doesn't bring it back.
-- Once they are in again, the same goes for whatever happened before analytics_opt_in_time. An organization whose first admin is
-- left out in any of these ways has nobody else, so its events don't pass to the next admin.
select p.org_id, p.customer_id, (c.analytics_opt_out_time is not null)::boolean as opted_out, c.analytics_opt_in_time from (
  select ''::text as org_id, id as customer_id from customers where id = any(@customer_ids::char(20)[])
  union all
  (select distinct on (org_id) org_id::text, customer_id from org_members
   where org_id = any(@org_ids::char(20)[]) and role = 'ORG_ROLE_ADMIN'
   order by org_id, create_time, customer_id)
) p
join customers c on c.id = p.customer_id
where lower(c.email) <> all(@demo_emails::text[]);

-- name: ListUnreportedSignups :many
-- Customers without a signup event, by id, and how each came. A sign-up makes the account, its identity and its membership in
-- one transaction, and its own organization too unless it joins one, so all of these have the same create_time. provider is empty
-- for a sign-up by email. org_id is null when the customer joined none, or isn't in it any more.
select distinct on (c.id) c.id, c.create_time,
  coalesce((select min(i.provider) from customer_identities i where i.customer_id = c.id and i.create_time = c.create_time), '')::text as provider,
  m.org_id, m.joined_via_domain, coalesce(o.create_time = c.create_time, false)::boolean as own_org
from customers c
left join org_members m on m.customer_id = c.id and m.create_time = c.create_time
left join orgs o on o.id = m.org_id
where c.id > @after_id::char(20)
  and not exists (
    select 1 from self_analytics_events e where e.project_id = @project_id and e.kind = 'signup' and e.key = c.id
  )
order by c.id, own_org desc, m.joined_via_domain nulls first, m.org_id
limit @page_size;

-- name: ListUnreportedProjects :many
-- Projects without a first_event_received event, by id.
select p.id, p.org_id from projects p
where p.id > @after_id::char(20) and p.deletion_time is null
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'first_event_received' and e.key = p.id
  )
order by p.id
limit @page_size;

-- name: ListUnreportedFirstInsights :many
-- The first charts of projects without a first_insight_created event, by the project's id. Charts saved together have the same
-- create_time, so chart_count is how many that save had.
select p.id, p.org_id, f.create_time, f.chart_count
from projects p
cross join lateral (
  select t.create_time, count(*) as chart_count
  from dashboards d
  join dashboard_tiles t on t.dashboard_id = d.id
  where d.project_id = p.id and t.kind = 1
  group by t.create_time
  order by t.create_time
  limit 1
) f
where p.id > @after_id::char(20) and p.deletion_time is null
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'first_insight_created' and e.key = p.id
  )
order by p.id
limit @page_size;

-- name: ListChangedSubscriptions :many
-- Subscriptions that are new since the last look or not as it saw them, by id. The last_ columns are null for a new one.
select s.id, s.org_id, s.create_time, s.status, s.plan_slug, s.current_period_start, s.price_cents, s.currency,
  s.provider_updated_at, l.status as last_status, l.plan_slug as last_plan_slug, l.current_period_start as last_period_start
from billing_subscriptions s
left join self_analytics_subscriptions l on l.project_id = @project_id and l.subscription_id = s.id
where s.id > @after_id::char(20)
  and (l.status, l.plan_slug, l.current_period_start) is distinct from (s.status, s.plan_slug, s.current_period_start)
order by s.id
limit @page_size;

-- name: ListUnsentSelfAnalyticsEvents :many
select kind, key, event from self_analytics_events
where project_id = @project_id and sent_time is null
order by create_time, kind, key
limit @page_size;
