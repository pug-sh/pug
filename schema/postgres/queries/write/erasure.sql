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
-- One that moved on since belongs to another writer, such as the compliance worker during the
-- cutover, which may have completed it.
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
