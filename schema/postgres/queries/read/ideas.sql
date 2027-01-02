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
-- How many ideas the project has, how many it ever had for an outcome, without those that only pug tried, and that outcome as
-- whatever there is about it says it, null when there is nothing. Whoever asks holds the project's lock, so this hands over no
-- deleted idea, however many there are.
select
  (select count(*) from ideas k where k.project_id = @project_id and k.delete_time is null) as kept,
  (select count(*) from ideas t where t.project_id = @project_id and t.outcome_key = @outcome_key and not t.found) as tried,
  (select o.outcome from ideas o where o.project_id = @project_id and o.outcome_key = @outcome_key and o.outcome is not null limit 1) as outcome;

-- name: ListIdeasToTest :many
-- The ideas of live projects with their project's time zone, the longest untested first. Those that the nightly job has tried in
-- vain come after all others, the longest untried first, or a few of them could take its time every night. Which of them have
-- their turn is for the caller to say, since one zone that Postgres doesn't know would fail this query for all.
select sqlc.embed(i), p.reporting_timezone from ideas i
join projects p on p.id = i.project_id
where i.delete_time is null and p.deletion_time is null
order by i.attempt_time nulls first, i.test_time nulls first, i.id;

-- name: GetIdeaOrFind :one
-- One of the project's ideas, or something that pug tried by itself. A deleted one has no event.
select * from ideas
where project_id = @project_id and id = @id and event is not null;

-- name: ListFinds :many
-- What pug tried in its last search for each outcome, and nobody has as an idea.
select i.* from ideas i
join idea_searches s on s.project_id = i.project_id and s.outcome_key = i.outcome_key and s.search_time = i.search_time
where i.project_id = @project_id and i.delete_time is not null and i.event is not null;

-- name: ListWhatHoldsUp :many
-- What holds up, and for which outcome: of the project's ideas, and of what pug tried in its last searches.
select i.outcome_key, i.event from ideas i
left join idea_searches s on s.project_id = i.project_id and s.outcome_key = i.outcome_key
where i.project_id = @project_id and i.event is not null and i.test->>'verdict' = 'VERDICT_HOLDS_UP'
  and (i.delete_time is null or i.search_time = s.search_time);

-- name: ListIdeasOfOutcome :many
-- Everything that was ever tried for an outcome, by the project or by pug, and also what somebody deleted.
select * from ideas
where project_id = @project_id and outcome_key = @outcome_key;

-- name: ListIdeaSearches :many
-- The project's last search for each outcome.
select * from idea_searches
where project_id = @project_id and search_time is not null;

-- name: ListSearchTimes :many
-- When pug last searched for each outcome of the live projects, and when it last began to, which is unset once it has.
select s.project_id, s.outcome_key, s.search_time, s.attempt_time from idea_searches s
join projects p on p.id = s.project_id
where p.deletion_time is null;

-- name: ListTries :many
-- Those of some of the project's ideas, the newest first.
select * from idea_tries
where project_id = @project_id and idea_id = any(@idea_ids::text[])
order by start_time desc, id desc;

-- name: GetOtherTry :one
-- The try that runs for the same outcome as one of the project's ideas, or as something that pug tried, with another idea. There is
-- one at most.
select t.id, t.idea_id from idea_tries t
join ideas i on i.project_id = t.project_id and i.outcome_key = t.outcome_key
where i.project_id = @project_id and i.id = @id and t.idea_id <> i.id and t.end_time is null;

-- name: ListOpenTries :many
-- The tries of live projects that run and have no result yet, each with its idea and its project's time zone, the longest unseen
-- first.
select t.id as try_id, sqlc.embed(i), p.reporting_timezone from idea_tries t
join ideas i on i.id = t.idea_id
join projects p on p.id = t.project_id
where t.end_time is null and t.state->'result' is null and p.deletion_time is null
order by t.look_time, t.id;
