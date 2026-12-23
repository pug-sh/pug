-- name: SetAlertSubscription :execrows
-- Writes nothing for someone outside the project's org, or for a project that isn't live.
insert into alert_subscriptions (customer_id, project_id, subscribed)
select m.customer_id, p.id, @subscribed::boolean
from projects p
join org_members m on m.org_id = p.org_id
where p.id = @project_id and p.deletion_time is null and m.customer_id = @customer_id
on conflict (customer_id, project_id) do update set subscribed = excluded.subscribed;

-- name: UnsubscribeByAlertToken :one
-- Turns off alerts for the person and project an email's token names, even for someone who has left the org: if they
-- come back, they still get none.
with email as (
  select e.customer_id, p.id as project_id, p.display_name
  from alert_emails e
  join annotations a on a.id = e.annotation_id
  join projects p on p.id = a.project_id
  where e.unsubscribe_token = @unsubscribe_token
), choice as (
  insert into alert_subscriptions (customer_id, project_id, subscribed)
  select customer_id, project_id, false from email
  on conflict (customer_id, project_id) do update set subscribed = false
)
select project_id, display_name from email;
