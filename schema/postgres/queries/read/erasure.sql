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

-- name: ListBatchedEraseRequests :many
-- Processing erase requests in a batch, with the batch's create_time and checked_at and the
-- project's org: the requests a pass checks. By batch, then id.
select r.id, r.project_id, r.profile_id, r.distinct_ids,
  b.id as batch_id,
  coalesce(r.first_statement, 0)::integer as first_statement,
  coalesce(r.statement_count, 0)::integer as statement_count,
  r.done_tables, b.create_time, b.checked_at, p.org_id
from compliance_requests r
join erasure_batches b on b.id = r.batch_id
join projects p on p.id = r.project_id
where r.kind = 'erase' and r.status = 'processing'
order by b.id, r.id;

-- name: ListBatchErasureStatements :many
-- The statements of batches, by batch, table and number.
select batch_id, table_name, statement, queued_at, done_at
from erasure_statements
where batch_id = any (@batch_ids::char(20)[])
order by batch_id, table_name, statement;

-- name: ListUnsentErasureNotices :many
-- The notices whose mail jobs a pass has not published yet, oldest first.
select id, org_id from erasure_notices where sent_at is null order by create_time, id;

-- name: GetErasureNotice :one
select id, org_id from erasure_notices where id = @id::char(20);

-- name: CountErasureNoticeRequests :one
-- How many requests a notice tells of. Requests go with their project, so a notice whose projects
-- are all gone has none.
select count(*) from compliance_requests where notice_id = @notice_id::char(20);

-- name: ListErasureNoticeRequests :many
-- The first row_limit requests a notice tells of, with their projects' names, in the order they
-- completed, and on each row how many it tells of in all, counted before the limit. One read gives
-- both, so a project purged between two reads can't leave a total its list contradicts.
select r.id, p.display_name as project_name, r.requested_at, r.completed_at,
  count(*) over () as total
from compliance_requests r
join projects p on p.id = r.project_id
where r.notice_id = @notice_id::char(20)
order by r.completed_at, r.id
limit @row_limit;

-- name: ListOrgAdmins :many
-- An org's admins: who an erasure notice mails.
select om.customer_id
from org_members om
where om.org_id = @org_id::char(20) and om.role = 'ORG_ROLE_ADMIN'
order by om.create_time, om.customer_id;

-- name: GetOrgAdminEmail :one
-- A customer's address while they are an admin of the org: an erasure notice's mail goes to the
-- org's admins as they are when it sends, not when the pass published it.
select c.email
from org_members om
join customers c on c.id = om.customer_id
where om.org_id = @org_id::char(20) and om.customer_id = @customer_id::char(20)
  and om.role = 'ORG_ROLE_ADMIN';

-- name: HasStalledEraseRequests :one
-- An erase request still pending an hour after it was made: the pass freezes a
-- pending request within one run, so it is not running, or keeps failing.
select exists (
  select 1 from compliance_requests
  where kind = 'erase'
    and status = 'pending'
    and requested_at < now() - interval '1 hour'
);
