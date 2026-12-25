-- name: ListAlertRecipients :many
-- The people in a live project's org, or only customer_id unless it is null, each with whether they get each kind of its
-- alert emails: the choice they made or, without one, their role's default. The setting, the queue and every send read
-- it here, so they can't disagree.
select c.id as customer_id, c.email, (c.email_verified_at is not null)::boolean as email_verified,
  coalesce(s.subscribed, m.role in ('ORG_ROLE_ADMIN', 'ORG_ROLE_MEMBER'))::boolean as traffic_gap_subscribed,
  coalesce(s.traffic_source_subscribed, m.role in ('ORG_ROLE_ADMIN', 'ORG_ROLE_MEMBER'))::boolean as traffic_source_subscribed,
  coalesce(s.week_summary_subscribed, false)::boolean as week_summary_subscribed
from projects p
join org_members m on m.org_id = p.org_id
join customers c on c.id = m.customer_id
left join alert_subscriptions s on s.customer_id = c.id and s.project_id = p.id
where p.id = @project_id and p.deletion_time is null
  and (sqlc.narg('customer_id')::char(20) is null or m.customer_id = sqlc.narg('customer_id')::char(20))
order by c.id;

-- name: GetAlertByToken :one
select coalesce(a.origin, 'WEEK_SUMMARY')::text as kind, p.id as project_id, p.display_name as project_name
from alert_emails e
left join annotations a on a.id = e.annotation_id
left join week_summaries w on w.id = e.week_summary_id
join projects p on p.id = coalesce(a.project_id, w.project_id)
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

-- name: ListAlertWeeks :many
-- The weeks that people are emailed about: those of live projects in which something stood out, worked out after
-- created_after.
select w.id, w.project_id
from week_summaries w
join projects p on p.id = w.project_id
where not w.quiet and w.create_time > @created_after and p.deletion_time is null
order by w.create_time, w.id;

-- name: ListAlertedTrafficSources :many
-- The traffic source notes that people were first emailed about after queued_after, or are about to be, with their details
-- as they are now. A dismissed one counts too, and so does one whose email may have arrived.
select a.id, a.project_id, a.details, min(e.create_time)::timestamptz as queued_time
from alert_emails e
join annotations a on a.id = e.annotation_id
where a.origin = 'ORIGIN_TRAFFIC_SOURCE' and e.state in ('sent', 'pending')
group by a.id
having min(e.create_time) > @queued_after::timestamptz
order by a.id;

-- name: ListDueAlertEmails :many
-- The ones about traffic gaps come first, since they are few and many about surges could take up the whole pass. The
-- weekly ones come last: a Monday has many, and they can wait.
select e.id
from alert_emails e
left join annotations a on a.id = e.annotation_id
where e.state = 'pending' and e.next_attempt_time <= @due_by
  and coalesce(a.origin, 'WEEK_SUMMARY') = any(@kinds::text[])
order by case a.origin when 'ORIGIN_TRAFFIC_GAP' then 1 when 'ORIGIN_TRAFFIC_SOURCE' then 2 else 3 end, e.create_time, e.id;

-- name: GetPendingAlertEmail :one
-- Its details are the note's as the email was queued, or the week's. One from before they were kept has the note's own.
-- note_details are the note's as they are now. may_have_arrived is whether one of its tries left no result: it then has no
-- error.
select coalesce(e.annotation_id, e.week_summary_id)::text as subject_id, e.customer_id, e.unsubscribe_token,
  e.attempt_count, (e.attempt_count > 0 and e.error is null)::boolean as may_have_arrived, e.create_time,
  coalesce(e.details, a.details, w.details) as details, a.details as note_details,
  coalesce(a.origin, 'WEEK_SUMMARY')::text as kind, p.id as project_id, a.start_time, a.end_time,
  (a.delete_time is not null)::boolean as note_dismissed, p.display_name as project_name, p.reporting_timezone
from alert_emails e
left join annotations a on a.id = e.annotation_id
left join week_summaries w on w.id = e.week_summary_id
join projects p on p.id = coalesce(a.project_id, w.project_id)
where e.id = @id and e.state = 'pending';
