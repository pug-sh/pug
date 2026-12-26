-- name: ListIdeas :many
-- Newest first.
select * from ideas
where project_id = @project_id and delete_time is null
order by create_time desc, id desc;

-- name: GetIdea :one
select * from ideas
where project_id = @project_id and id = @id and delete_time is null;

-- name: FindIdea :one
-- The idea with these keys, also when it was deleted.
select * from ideas
where project_id = @project_id and outcome_key = @outcome_key and event_key = @event_key;

-- name: CountIdeas :one
-- How many ideas the project has, how many it ever had for an outcome, and that outcome as those it has say it, null when it
-- has none. Whoever asks holds the project's lock, so this reads no deleted idea, however many there are.
select
  (select count(*) from ideas k where k.project_id = @project_id and k.delete_time is null) as kept,
  (select count(*) from ideas t where t.project_id = @project_id and t.outcome_key = @outcome_key) as tried,
  (select o.outcome from ideas o where o.project_id = @project_id and o.outcome_key = @outcome_key and o.delete_time is null limit 1) as outcome;

-- name: ListIdeasToTest :many
-- The ideas of live projects with their project's time zone, the longest untested first. Those that the nightly job has tried in
-- vain come after all others, the longest untried first, or a few of them could take its time every night. Which of them have
-- their turn is for the caller to say, since one zone that Postgres doesn't know would fail this query for all.
select sqlc.embed(i), p.reporting_timezone from ideas i
join projects p on p.id = i.project_id
where i.delete_time is null and p.deletion_time is null
order by i.attempt_time nulls first, i.test_time nulls first, i.id;
