-- name: FreezeEraseRequest :execrows
-- Moves a pending erase request to processing, recording its identifiers and
-- event count unless it has them already. Matches nothing once the request left
-- pending, or is gone.
update compliance_requests
set distinct_ids    = coalesce(distinct_ids, @distinct_ids::text[]),
    events_affected = case when distinct_ids is null then @events_affected::bigint
                      else events_affected end,
    status          = 'processing'
where id = @id and project_id = @project_id and kind = 'erase' and status = 'pending';

-- name: FailEraseRequest :execrows
-- Fails an erase request the pass can't erase, while it still has the status the pass read it in.
-- One that moved on since belongs to another writer, such as the old worker during the cutover,
-- which may have completed it.
update compliance_requests
set status = 'failed', error = @error
where id = @id and project_id = @project_id and kind = 'erase' and status = @status;

-- name: CreateErasureBatch :exec
insert into erasure_batches (id) values (@id);

-- name: PlaceEraseRequest :execrows
-- Puts a processing erase request in no batch into a batch: its statement numbers, and the tables
-- it has nothing to delete on, which it is done on from the start.
update compliance_requests
set batch_id        = @batch_id::char(20),
    first_statement = @first_statement::integer,
    statement_count = @statement_count::integer,
    done_tables     = @done_tables::text[]
where id = @id and project_id = @project_id and kind = 'erase'
  and status = 'processing' and batch_id is null;

-- name: CreateErasureStatement :exec
insert into erasure_statements (batch_id, table_name, statement)
values (@batch_id, @table_name, @statement);

-- name: MarkErasureStatementQueued :exec
-- Records ClickHouse's time right after a statement was queued, the cut its row checks use.
update erasure_statements
set queued_at = @queued_at
where batch_id = @batch_id and table_name = @table_name and statement = @statement
  and queued_at is null;

-- name: MarkErasureStatementDone :exec
-- Records that a pass saw a statement's mutation done.
update erasure_statements
set done_at = @done_at
where batch_id = @batch_id::char(20) and table_name = @table_name and statement = @statement::integer
  and done_at is null;

-- name: SetEraseRequestDoneTables :exec
-- Records the tables a processing erase request in a batch is done on.
update compliance_requests
set done_tables = @done_tables::text[]
where id = @id and project_id = @project_id and kind = 'erase' and status = 'processing'
  and batch_id = @batch_id::char(20);

-- name: AddErasedSessions :exec
-- Adds to the sessions whose recordings go with an erase request. Written before they go: a chunk
-- of one that is saved later can name someone else, and only this ties it to the request.
update compliance_requests
set session_ids = array(select unnest(session_ids) union select unnest(@session_ids::text[]))
where id = @id and project_id = @project_id and kind = 'erase';

-- name: MarkErasureBatchChecked :exec
-- Records when a batch's scheduled row check ran.
update erasure_batches set checked_at = @checked_at where id = @id;

-- name: RequeueEraseRequest :execrows
-- Takes a processing erase request out of its batch, so that the next batch takes it, on every
-- table.
update compliance_requests
set batch_id = null, first_statement = null, statement_count = null, done_tables = '{}'
where id = @id and project_id = @project_id and kind = 'erase' and status = 'processing'
  and batch_id = @batch_id::char(20);

-- name: CompleteEraseRequest :execrows
-- Completes a processing erase request in a batch.
-- One another writer moved on, such as the old worker during the cutover, is left as it is.
-- Not now(), which is when the transaction began, before it waited for note writes: a recording
-- chunk that arrived during the wait would count as sent after the erasure.
update compliance_requests
set status = 'completed', completed_at = clock_timestamp()
where id = @id and project_id = @project_id and kind = 'erase' and status = 'processing'
  and batch_id = @batch_id::char(20);
