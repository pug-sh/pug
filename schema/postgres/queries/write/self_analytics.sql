-- name: CreateSelfAnalyticsEvents :exec
-- Stores events for the job to send. One that waits already stays as it is, and so does the mark of one that was sent.
insert into self_analytics_events (project_id, kind, key, customer_id, event)
select @project_id::text, unnest(@kinds::text[]), unnest(@keys::text[]), unnest(@customer_ids::text[]), unnest(@events::text[])::jsonb
on conflict do nothing;

-- name: MarkSelfAnalyticsEventsSent :exec
update self_analytics_events set event = null, sent_time = now()
where project_id = @project_id and sent_time is null
  and (kind, key) in (select unnest(@kinds::text[]), unnest(@keys::text[]));

-- name: SaveSelfAnalyticsSubscription :exec
insert into self_analytics_subscriptions (project_id, subscription_id, status, plan_slug, current_period_start)
values (@project_id, @subscription_id, @status, @plan_slug, @current_period_start)
on conflict (project_id, subscription_id) do update set
  status = excluded.status, plan_slug = excluded.plan_slug, current_period_start = excluded.current_period_start;
