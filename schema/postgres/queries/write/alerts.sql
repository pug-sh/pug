-- name: SetAlertSubscription :execrows
-- Stores a choice about each kind that isn't null, and keeps the others. Writes nothing for someone outside the project's
-- org, or for a project that isn't live.
insert into alert_subscriptions (customer_id, project_id, subscribed, traffic_source_subscribed, week_summary_subscribed)
select m.customer_id, p.id, sqlc.narg('traffic_gap')::boolean, sqlc.narg('traffic_source')::boolean,
  sqlc.narg('week_summary')::boolean
from projects p
join org_members m on m.org_id = p.org_id
where p.id = @project_id and p.deletion_time is null and m.customer_id = @customer_id
on conflict (customer_id, project_id) do update set
  subscribed = coalesce(excluded.subscribed, alert_subscriptions.subscribed),
  traffic_source_subscribed = coalesce(excluded.traffic_source_subscribed, alert_subscriptions.traffic_source_subscribed),
  week_summary_subscribed = coalesce(excluded.week_summary_subscribed, alert_subscriptions.week_summary_subscribed);

-- name: UnsubscribeByAlertToken :one
-- Turns off the email's kind of alert, or every kind, for the person and project its token names, even for someone who has
-- left the org: if they come back, it is still off.
with email as (
  select e.customer_id, coalesce(a.origin, 'WEEK_SUMMARY')::text as kind, p.id as project_id, p.display_name as project_name
  from alert_emails e
  left join annotations a on a.id = e.annotation_id
  left join week_summaries w on w.id = e.week_summary_id
  join projects p on p.id = coalesce(a.project_id, w.project_id)
  where e.unsubscribe_token = @unsubscribe_token
), choice as (
  insert into alert_subscriptions (customer_id, project_id, subscribed, traffic_source_subscribed, week_summary_subscribed)
  select customer_id, project_id,
    case when @every_kind::boolean or kind = 'ORIGIN_TRAFFIC_GAP' then false end,
    case when @every_kind::boolean or kind = 'ORIGIN_TRAFFIC_SOURCE' then false end,
    case when @every_kind::boolean or kind = 'WEEK_SUMMARY' then false end
  from email
  on conflict (customer_id, project_id) do update set
    subscribed = coalesce(excluded.subscribed, alert_subscriptions.subscribed),
    traffic_source_subscribed = coalesce(excluded.traffic_source_subscribed, alert_subscriptions.traffic_source_subscribed),
    week_summary_subscribed = coalesce(excluded.week_summary_subscribed, alert_subscriptions.week_summary_subscribed)
)
select kind, project_id, project_name from email;

-- name: CreateAlertEmail :execrows
-- An email about a note or a week. Writes nothing for someone who already has one about it, sent or not.
insert into alert_emails (id, annotation_id, week_summary_id, customer_id, unsubscribe_token, state, next_attempt_time,
  create_time, details)
values (@id, sqlc.narg('annotation_id'), sqlc.narg('week_summary_id'), @customer_id, @unsubscribe_token, 'pending', @create_time,
  @create_time, @details)
on conflict do nothing;

-- name: StartAlertEmailTry :execrows
-- Counts a try before it is made. It also clears the error, which then stays empty if the try leaves no result. Writes
-- nothing if another pass has counted one since attempt_count was read.
update alert_emails set attempt_count = attempt_count + 1, next_attempt_time = @next_attempt_time, error = null
where id = @id and state = 'pending' and attempt_count = @attempt_count;

-- name: SetAlertEmailState :exec
-- Stores what became of a pending email. An empty error is stored as none.
update alert_emails
set state = @state::text, error = nullif(@error::text, ''), sent_time = case when @state::text = 'sent' then now() end
where id = @id and state = 'pending';
