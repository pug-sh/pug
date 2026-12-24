-- name: ListAlertRecipients :many
-- The people in a live project's org, or only customer_id unless it is null, each with whether they get each kind of its
-- alert emails: the choice they made or, without one, their role's default. The setting, the queue and every send read
-- it here, so they can't disagree.
select c.id as customer_id, c.email, (c.email_verified_at is not null)::boolean as email_verified,
  coalesce(s.subscribed, m.role in ('ORG_ROLE_ADMIN', 'ORG_ROLE_MEMBER'))::boolean as traffic_gap_subscribed,
  coalesce(s.traffic_source_subscribed, m.role in ('ORG_ROLE_ADMIN', 'ORG_ROLE_MEMBER'))::boolean as traffic_source_subscribed
from projects p
join org_members m on m.org_id = p.org_id
join customers c on c.id = m.customer_id
left join alert_subscriptions s on s.customer_id = c.id and s.project_id = p.id
where p.id = @project_id and p.deletion_time is null
  and (sqlc.narg('customer_id')::char(20) is null or m.customer_id = sqlc.narg('customer_id')::char(20))
order by c.id;

-- name: GetAlertByToken :one
select a.origin, p.id as project_id, p.display_name as project_name
from alert_emails e
join annotations a on a.id = e.annotation_id
join projects p on p.id = a.project_id
where e.unsubscribe_token = @unsubscribe_token;

-- name: ListAlertNotes :many
-- The notes that people are emailed about: traffic gaps and traffic sources of live projects, created after created_after
-- and not dismissed. Extending a note leaves its create_time, so it isn't news again. A new gap note starts 48 to 48.5
-- hours before it is written, and a new source note yesterday at the earliest, so one that starts 3 days before is about
-- past data, and no news either.
select a.id, a.project_id, a.origin, a.details, a.start_time, a.end_time, a.create_time, p.create_time as project_create_time
from annotations a
join projects p on p.id = a.project_id
where a.origin in ('ORIGIN_TRAFFIC_GAP', 'ORIGIN_TRAFFIC_SOURCE') and a.create_time > @created_after and a.delete_time is null
  and a.start_time > a.create_time - interval '3 days' and p.deletion_time is null
order by a.create_time, a.id;

-- name: ListAlertedTrafficSources :many
-- The traffic source notes that people were first emailed about after queued_after, or are about to be, with their details
-- as they are now. A dismissed one counts too.
select a.id, a.project_id, a.details, min(e.create_time)::timestamptz as queued_time
from alert_emails e
join annotations a on a.id = e.annotation_id
where a.origin = 'ORIGIN_TRAFFIC_SOURCE' and e.state in ('sent', 'pending')
group by a.id
having min(e.create_time) > @queued_after::timestamptz
order by a.id;

-- name: ListDueAlertEmails :many
-- The ones about traffic gaps come first. They are few, and many about surges could take up the whole pass.
select e.id
from alert_emails e
join annotations a on a.id = e.annotation_id
where e.state = 'pending' and e.next_attempt_time <= @due_by and a.origin = any(@origins::text[])
order by a.origin = 'ORIGIN_TRAFFIC_GAP' desc, e.create_time, e.id;

-- name: GetPendingAlertEmail :one
-- Its details are the note's as the email was queued. One from before they were kept has the note's own.
select e.annotation_id, e.customer_id, e.unsubscribe_token, e.attempt_count, e.create_time,
  coalesce(e.details, a.details) as details, a.origin,
  a.project_id, a.start_time, (a.delete_time is not null)::boolean as note_dismissed,
  p.display_name as project_name, p.reporting_timezone
from alert_emails e
join annotations a on a.id = e.annotation_id
join projects p on p.id = a.project_id
where e.id = @id and e.state = 'pending';
