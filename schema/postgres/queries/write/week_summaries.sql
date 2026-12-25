-- name: CreateWeekSummary :execrows
-- Writes nothing for a week that is stored already.
insert into week_summaries (id, project_id, week, quiet, details, create_time)
values (@id, @project_id, @week, @quiet, @details, @create_time)
on conflict (project_id, week) do nothing;

-- name: ClearWeekSummaries :exec
-- Empties the weeks worked out before created_before. The row stays: it says that the week is done, and an email about it
-- finds its project for the unsubscribe link.
update week_summaries set details = '{}' where create_time < @created_before and details <> '{}';
