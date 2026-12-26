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
-- A deleted idea has only the keys of its event and outcome, so it gets both back from whoever wrote it again.
update ideas
set delete_time = null, event = @event, outcome = @outcome
where project_id = @project_id and id = @id
returning *;

-- name: RenameIdea :one
update ideas
set display_name = @display_name
where project_id = @project_id and id = @id and delete_time is null
returning *;

-- name: DeleteIdea :execrows
-- A filter can name a person, and so can a name, so nothing of what the idea said stays.
update ideas
set delete_time = now(), display_name = '', event = null, outcome = null
where project_id = @project_id and id = @id and delete_time is null;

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
