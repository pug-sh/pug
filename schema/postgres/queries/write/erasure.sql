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
