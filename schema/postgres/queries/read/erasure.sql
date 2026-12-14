-- name: ListPendingEraseRequests :many
-- The erase requests the pass freezes next, oldest first. frozen says the request
-- has its identifiers already, as a reopened one does.
select id, project_id, profile_id, external_id, distinct_ids,
  (distinct_ids is not null)::boolean as frozen
from compliance_requests
where kind = 'erase' and status = 'pending'
order by requested_at, id
limit @row_limit;

-- name: ListUnbatchedEraseRequests :many
-- Processing erase requests in no batch, oldest first: the ones the next batch takes.
select id, project_id, profile_id, distinct_ids
from compliance_requests
where kind = 'erase' and status = 'processing' and batch_id is null
order by requested_at, id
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
