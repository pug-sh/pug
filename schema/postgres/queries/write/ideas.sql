-- name: LockProjectForIdeas :exec
-- Makes the project's other creates of an idea wait for the transaction to end, so that two can't both find room for one
-- more or miss each other's. An insert that only references the project takes a weaker lock and goes on.
select 1 from projects
where id = @id
for no key update;

-- name: CreateIdea :one
insert into ideas (id, project_id, event, outcome, event_key, outcome_key, tried_count, created_by)
values (@id, @project_id, @event, @outcome, @event_key, @outcome_key, @tried_count, @created_by)
returning *;

-- name: RestoreIdea :one
-- A deleted idea has only the keys of its event and outcome, so it gets both back from whoever wrote it again. What pug tried
-- becomes the project's own in the same way. A try that still runs is one that an older server left, and ends.
with tried as (
  update idea_tries
  set end_time = greatest(now(), start_time)
  where idea_tries.project_id = @project_id and idea_id = @id and end_time is null
)
update ideas
set delete_time = null, event = @event, outcome = @outcome, created_by = coalesce(created_by, @created_by)
where ideas.project_id = @project_id and ideas.id = @id
returning *;

-- name: RenameIdea :one
update ideas
set display_name = @display_name
where project_id = @project_id and id = @id and delete_time is null
returning *;

-- name: DeleteIdea :execrows
-- A filter can name a person, and so can a name, so nothing of what the idea said stays. Its tries hold only numbers, and the
-- one that runs ends.
with tried as (
  update idea_tries
  set end_time = greatest(now(), start_time)
  where idea_tries.project_id = @project_id and idea_id = @id and end_time is null
)
update ideas
set delete_time = now(), display_name = '', event = null, outcome = null
where ideas.project_id = @project_id and ideas.id = @id and delete_time is null;

-- name: SaveIdeaTest :one
-- Stores the test that follows the one of last_test_time, which is unset when it is the first. No row comes back when the
-- idea was deleted meanwhile, or somebody else tested it: since last_test_time, or later than test_time.
update ideas
set test = @test, test_time = @test_time, attempt_time = null
where project_id = @project_id and id = @id and delete_time is null
  and test_time is not distinct from sqlc.narg('last_test_time')::timestamptz
  and (test_time is null or test_time <= @test_time)
returning *;

-- name: MarkIdeasAttempted :many
-- The nightly job marks ideas before it tests them, and SaveIdeaTest takes the mark away. Only those that come back are still
-- to be tested: one that was deleted since the job listed it, or whose project was, gets no mark. Neither does one that was
-- tested since the project's midnight, or marked, since a run that lost its lock can go on beside a later one. Nor one whose
-- project has got another time zone, and with it another midnight, so the next run looks at it again.
update ideas
set attempt_time = @attempt_time::timestamptz
where project_id = @project_id and id = any(@ids::text[]) and delete_time is null
  and (test_time is null or test_time < @midnight) and (attempt_time is null or attempt_time < @midnight)
  and exists (select 1 from projects p
    where p.id = ideas.project_id and p.deletion_time is null and p.reporting_timezone = @reporting_timezone)
returning id;

-- name: MarkSearchAttempted :execrows
-- The nightly job marks a search before it begins, and SaveSearch takes the mark away. No row means that this one has no turn any
-- more: another run searched or began to meanwhile, or the project was deleted or has got another time zone.
insert into idea_searches (project_id, outcome_key, attempt_time)
select p.id, @outcome_key::bytea, @attempt_time::timestamptz from projects p
where p.id = @project_id and p.deletion_time is null and p.reporting_timezone = @reporting_timezone
on conflict (project_id, outcome_key) do update
set attempt_time = excluded.attempt_time
where (idea_searches.search_time is null or idea_searches.search_time < @searched_before)
  and (idea_searches.attempt_time is null or idea_searches.attempt_time < @midnight);

-- name: SaveSearch :execrows
-- Stores the search that follows the one of last_search_time, which is unset when it is the first. No row means that somebody else
-- stored one since.
insert into idea_searches (project_id, outcome_key, result, step_keys, search_time)
values (@project_id, @outcome_key, @result, @step_keys, @search_time)
on conflict (project_id, outcome_key) do update
set result = excluded.result, step_keys = excluded.step_keys, search_time = excluded.search_time, attempt_time = null
where idea_searches.search_time is not distinct from sqlc.narg('last_search_time')::timestamptz;

-- name: SaveFind :exec
-- What a search found out about something that it tried. What has become the project's own idea meanwhile stays as it is, also
-- when somebody has tested it since and then deleted it. A new one has the same create_time and delete_time, which makes it found.
insert into ideas (
  id, project_id, event, outcome, event_key, outcome_key, tried_count, test, test_time, create_time, delete_time, search_time)
values (
  @id, @project_id, @event, @outcome, @event_key, @outcome_key, @tried_count, @test, @search_time, @search_time, @search_time, @search_time)
on conflict (project_id, outcome_key, event_key) do update
set event = excluded.event, outcome = excluded.outcome, test = excluded.test, test_time = excluded.test_time, search_time = excluded.search_time
where ideas.delete_time is not null and (ideas.test_time is null or ideas.test_time <= excluded.test_time);

-- name: ForgetOutcomes :exec
-- Takes out what pug tried for anything that is no outcome of the project's any more, such as a goal that somebody deleted: its
-- filters can name a person. What was the project's own once stays as any deleted idea does, with its keys alone.
with searches as (
  delete from idea_searches s
  where s.project_id = @project_id and s.outcome_key <> all(@outcome_keys::bytea[])
), finds as (
  delete from ideas f
  where f.project_id = @project_id and f.outcome_key <> all(@outcome_keys::bytea[]) and f.found
)
update ideas
set event = null, outcome = null
where ideas.project_id = @project_id and ideas.outcome_key <> all(@outcome_keys::bytea[]) and not ideas.found
  and ideas.delete_time is not null and ideas.event is not null;

-- name: ForgetOldFinds :exec
-- The same for what no search for an outcome has tried for long, or a site with new pages every week would keep them all.
with finds as (
  delete from ideas f
  where f.project_id = @project_id and f.outcome_key = @outcome_key and f.found and f.search_time < @tried_before
)
update ideas
set event = null, outcome = null
where ideas.project_id = @project_id and ideas.outcome_key = @outcome_key and not ideas.found and ideas.search_time < @tried_before
  and ideas.delete_time is not null and ideas.event is not null;

-- name: EndOtherTry :exec
-- Ends the try that runs for an outcome, unless it is this idea's.
update idea_tries
set end_time = greatest(@end_time::timestamptz, start_time)
where project_id = @project_id and outcome_key = @outcome_key and idea_id <> @idea_id and end_time is null;

-- name: CreateTry :exec
-- Nothing changes while one runs, which is this idea's then: somebody else has just begun it.
insert into idea_tries (id, project_id, idea_id, outcome_key, state, start_time, look_time)
values (@id, @project_id, @idea_id, @outcome_key, @state, @start_time, @start_time)
on conflict (project_id, outcome_key) where end_time is null do nothing;

-- name: EndTry :exec
update idea_tries
set end_time = greatest(@end_time::timestamptz, start_time)
where project_id = @project_id and idea_id = @idea_id and id = @id and end_time is null;

-- name: EndTriesOfDeletedIdeas :exec
-- DeleteIdea ends an idea's try. An older server's leaves it running, since that knows of none.
update idea_tries t
set end_time = greatest(now(), t.start_time)
from ideas i
where i.id = t.idea_id and i.delete_time is not null and t.end_time is null;

-- name: MarkTryLooked :execrows
-- The nightly job marks a try before it looks at it, so it does so once a day, whether that works or not. No row means that this
-- one has no turn any more: it has ended, another run has given it its result or has looked at it since the project's midnight, or
-- the project was deleted or has got another time zone.
update idea_tries
set look_time = @look_time
where idea_tries.id = @id and end_time is null and state->'result' is null and look_time < @midnight
  and exists (select 1 from projects p
    where p.id = idea_tries.project_id and p.deletion_time is null and p.reporting_timezone = @reporting_timezone);

-- name: SaveTry :exec
-- What a night says of a try. One that has ended meanwhile, or that another run has looked at, stays as it is.
update idea_tries
set state = @state, ending_nights = @ending_nights
where id = @id and end_time is null and look_time = @look_time;
