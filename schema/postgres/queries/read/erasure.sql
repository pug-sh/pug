-- name: ListPendingEraseRequests :many
-- The erase requests the pass freezes next, in turns: every project's oldest before any project's
-- second, and so on, each project's own oldest first. turn orders the projects within a round, so
-- the project that goes first changes from pass to pass. frozen says the request has its
-- identifiers already, as a reopened one does.
select id, project_id, profile_id, external_id, distinct_ids, frozen
from (
  select id, project_id, profile_id, external_id, distinct_ids, requested_at,
    (distinct_ids is not null)::boolean as frozen,
    row_number() over (partition by project_id order by requested_at, id) as round
  from compliance_requests
  where kind = 'erase' and status = 'pending'
) pending
order by round, md5(project_id || @turn::text), requested_at, id
limit @row_limit;

-- name: ListUnbatchedEraseRequests :many
-- Processing erase requests in no batch, the ones the next batch takes, in the same turns as
-- ListPendingEraseRequests.
select id, project_id, profile_id, distinct_ids
from (
  select id, project_id, profile_id, distinct_ids, requested_at,
    row_number() over (partition by project_id order by requested_at, id) as round
  from compliance_requests
  where kind = 'erase' and status = 'processing' and batch_id is null
) unbatched
order by round, md5(project_id || @turn::text), requested_at, id
limit @row_limit;

-- name: ListUnqueuedErasureStatements :many
-- The statements batches planned that no pass has queued, oldest batch first, that a processing
-- request still needs: one whose statement numbers cover the statement, and that isn't done on its
-- table. A statement whose requests have all gone, with their project, is never queued.
select s.batch_id, s.table_name, s.statement
from erasure_statements s
where s.queued_at is null
  and exists (
    select 1
    from compliance_requests r
    where r.batch_id = s.batch_id
      and r.kind = 'erase'
      and r.status = 'processing'
      and r.first_statement <= s.statement
      and s.statement < r.first_statement + r.statement_count
      and not (s.table_name = any (r.done_tables))
  )
order by s.batch_id, s.statement, s.table_name;

-- name: ListErasureStatementRequests :many
-- The processing erase requests whose statement numbers in a batch cover a statement, by id.
select id, project_id, profile_id, distinct_ids, first_statement, statement_count
from compliance_requests
where kind = 'erase' and status = 'processing'
  and batch_id = @batch_id::char(20)
  and first_statement <= @statement::integer
  and @statement::integer < first_statement + statement_count
order by id;

-- name: ListBatchedEraseRequests :many
-- Processing erase requests in a batch, with the batch's create_time and checked_at: the
-- requests a pass checks. By batch, then id.
select r.id, r.project_id, r.profile_id, r.distinct_ids,
  b.id as batch_id,
  coalesce(r.first_statement, 0)::integer as first_statement,
  coalesce(r.statement_count, 0)::integer as statement_count,
  r.done_tables, b.create_time, b.checked_at
from compliance_requests r
join erasure_batches b on b.id = r.batch_id
where r.kind = 'erase' and r.status = 'processing'
order by b.id, r.id;

-- name: ListBatchErasureStatements :many
-- The statements of batches, by batch, table and number.
select batch_id, table_name, statement, queued_at, done_at
from erasure_statements
where batch_id = any (@batch_ids::char(20)[])
order by batch_id, table_name, statement;

-- name: HasStalledEraseRequests :one
-- An erase request still pending an hour after it was made: the pass freezes a
-- pending request within one run, so it is not running, or keeps failing.
select exists (
  select 1 from compliance_requests
  where kind = 'erase'
    and status = 'pending'
    and requested_at < now() - interval '1 hour'
);
