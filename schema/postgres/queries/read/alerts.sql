-- name: ListAlertRecipients :many
-- The people in a live project's org, or only customer_id unless it is null, each with whether they get the project's
-- alert emails: the choice they made or, without one, their role's default. The setting, the queue and every send read
-- it here, so they can't disagree.
select c.id as customer_id, c.email, (c.email_verified_at is not null)::boolean as email_verified,
  coalesce(s.subscribed, m.role in ('ORG_ROLE_ADMIN', 'ORG_ROLE_MEMBER'))::boolean as subscribed
from projects p
join org_members m on m.org_id = p.org_id
join customers c on c.id = m.customer_id
left join alert_subscriptions s on s.customer_id = c.id and s.project_id = p.id
where p.id = @project_id and p.deletion_time is null
  and (sqlc.narg('customer_id')::char(20) is null or m.customer_id = sqlc.narg('customer_id')::char(20))
order by c.id;

-- name: GetProjectNameByAlertToken :one
select p.display_name
from alert_emails e
join annotations a on a.id = e.annotation_id
join projects p on p.id = a.project_id
where e.unsubscribe_token = @unsubscribe_token;
