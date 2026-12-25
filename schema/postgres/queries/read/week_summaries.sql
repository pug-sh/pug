-- name: ListWeekSummaryProjects :many
-- The live projects that a member turned the weekly email on for. Their order is random, so that a few slow ones can't use
-- up every pass before the others get a turn.
select p.id, p.create_time, p.reporting_timezone
from projects p
where p.deletion_time is null and exists (
  select 1
  from alert_subscriptions s
  join org_members m on m.customer_id = s.customer_id and m.org_id = p.org_id
  where s.project_id = p.id and s.week_summary_subscribed
)
order by random();

-- name: HasWeekSummary :one
select exists (select 1 from week_summaries where project_id = @project_id and week = @week)::boolean;
