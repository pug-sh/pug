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

-- name: ListUnreportedMemberships :many
-- Memberships without their event, by key, the organization's id and the member's. Whoever made an organization has been in it
-- since its create_time, because one transaction stores both. The one that a sign-up makes is left out: there, the account has
-- this create_time too. Whoever leaves that organization and comes back has joined it.
select m.org_id, m.customer_id, m.role, m.create_time, m.joined_via_domain,
  (m.create_time = o.create_time)::boolean as made_it, (m.org_id || '/' || m.customer_id)::text as key
from org_members m
join orgs o on o.id = m.org_id
join customers c on c.id = m.customer_id
where m.org_id || '/' || m.customer_id > @after_key::text
  and not (m.create_time = o.create_time and c.create_time = o.create_time)
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.key = m.org_id || '/' || m.customer_id
      and e.kind = case when m.create_time = o.create_time then 'workspace_created' else 'workspace_joined' end
  )
order by key
limit @page_size;

-- name: ListUnreportedInvitations :many
-- Invitations without an invite_sent event or, once accepted, without an invite_accepted event, by id. No row says when one was
-- accepted, but whoever does joins at that moment. So invitee_id and joined_time are those of the member with its email, and null
-- if there is none or they had joined before it was sent.
select i.id, i.org_id, i.inviter_id, i.role, i.create_time, m.customer_id as invitee_id, m.create_time as joined_time
from org_invitations i
left join customers c on i.status = 'INVITATION_STATUS_ACCEPTED' and lower(c.email) = lower(i.email)
left join org_members m on m.org_id = i.org_id and m.customer_id = c.id and m.create_time >= i.create_time
where i.id > @after_id::char(20)
  and (
    not exists (select 1 from self_analytics_events e where e.project_id = @project_id and e.kind = 'invite_sent' and e.key = i.id)
    or m.customer_id is not null
      and not exists (select 1 from self_analytics_events e where e.project_id = @project_id and e.kind = 'invite_accepted' and e.key = i.id)
  )
order by i.id
limit @page_size;

-- name: ListUnreportedWorkspaceSettings :many
-- Domains and SSO connections without a workspace_settings_updated event, by id.
select s.id, s.org_id, s.create_time, s.setting from (
  select id, org_id, create_time, 'domain'::text as setting from org_domains
  union all
  select id, org_id, create_time, 'sso' from org_sso_connections
) s
where s.id > @after_id::char(20)
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'workspace_settings_updated' and e.key = s.id
  )
order by s.id
limit @page_size;

-- name: ListUnreportedNewProjects :many
-- Projects without a project_created event, by id. The one that an organization starts with is left out: one transaction makes
-- both, so they have the same create_time.
select p.id, p.org_id, p.create_time
from projects p
join orgs o on o.id = p.org_id
where p.id > @after_id::char(20) and p.deletion_time is null and p.create_time <> o.create_time
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'project_created' and e.key = p.id
  )
order by p.id
limit @page_size;

-- name: ListUnreportedTrafficGaps :many
-- Notes about a traffic gap without a project_went_quiet event, by id. One that somebody deleted counts too: the gap was there.
select a.id, a.project_id, p.org_id, a.start_time
from annotations a
join projects p on p.id = a.project_id
where a.id > @after_id::char(20) and a.origin = 'ORIGIN_TRAFFIC_GAP' and p.deletion_time is null
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'project_went_quiet' and e.key = a.id
  )
order by a.id
limit @page_size;

-- name: ListUnreportedMCPGrants :many
-- Grants without an integration_connected event or, once revoked, without an integration_disconnected event, by id. Only one whose
-- code was used ever connected an assistant. Those for a single project are left out, since migration 030 revoked them all.
select g.id, g.customer_id, g.code_used_at, g.revoke_time
from mcp_grants g
where g.id > @after_id::char(20) and g.code_used_at is not null and g.project_id is null
  and (
    not exists (select 1 from self_analytics_events e where e.project_id = @project_id and e.kind = 'integration_connected' and e.key = g.id)
    or g.revoke_time is not null
      and not exists (select 1 from self_analytics_events e where e.project_id = @project_id and e.kind = 'integration_disconnected' and e.key = g.id)
  )
order by g.id
limit @page_size;

-- name: ListUnreportedPaymentDeliveries :many
-- The provider's messages of these types without an event, by their ids. Only the provider's own code can read what one says.
select d.webhook_id, d.event_type, d.payload
from billing_webhook_deliveries d
where d.provider = @provider and d.webhook_id > @after_id::text and d.event_type = any(@event_types::text[])
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind in ('payment_succeeded', 'payment_failed') and e.key = d.webhook_id
  )
order by d.webhook_id
limit @page_size;

-- name: GetPaidSubscription :one
-- The subscription that a payment is for.
select id, org_id, plan_slug from billing_subscriptions
where provider = @provider and provider_sub_id = @provider_sub_id;

-- name: ListUnreportedFullPeriods :many
-- Present usage periods with enough events that their organization can have used up its free ones, without a free_events_used_up
-- event, by key, the organization's id and the period's first day. What is free is for the entitlement to say. It is never less
-- than free_events, the least that a plan has, or than the organization's own number.
select u.org_id, u.period_start, u.event_count, u.usage_computed_at,
  (u.org_id || '/' || to_char(u.period_start at time zone 'UTC', 'YYYY-MM-DD'))::text as key
from usage_periods u
left join billing_entitlements b on b.org_id = u.org_id
where u.org_id || '/' || to_char(u.period_start at time zone 'UTC', 'YYYY-MM-DD') > @after_key::text
  and u.period_start <= now() and u.period_end > now()
  and u.event_count >= least(@free_events::bigint, b.included_events_override)
  and not exists (
    select 1 from self_analytics_events e
    where e.project_id = @project_id and e.kind = 'free_events_used_up'
      and e.key = u.org_id || '/' || to_char(u.period_start at time zone 'UTC', 'YYYY-MM-DD')
  )
order by key
limit @page_size;

-- name: GetSelfAnalyticsLook :one
-- When a look begins that compares with the one before, and when the last of its kind did that went through, the epoch if none has:
-- both by Postgres's clock, as an opt-in is.
select now()::timestamptz as start_time,
  coalesce((select last_run_at from cron_state where task = @task), 'epoch')::timestamptz as last_start_time;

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

-- name: ListChangedRoles :many
-- Members who are new since the last look or have another role than it saw, by key, the ids of their organization and their
-- account. last_role is null for a new one. Nothing says when a role changed, so seen_time is now.
select m.org_id, m.customer_id, m.create_time, m.role, l.role as last_role, now()::timestamptz as seen_time,
  (m.org_id || '/' || m.customer_id)::text as key
from org_members m
left join self_analytics_members l on l.org_id = m.org_id and l.customer_id = m.customer_id and l.project_id = @project_id
where m.org_id || '/' || m.customer_id > @after_key::text and l.role is distinct from m.role
order by key
limit @page_size;

-- name: ListUnsentSelfAnalyticsEvents :many
select kind, key, event from self_analytics_events
where project_id = @project_id and sent_time is null
order by create_time, kind, key
limit @page_size;
