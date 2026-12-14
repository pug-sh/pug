-- name: CreateComplianceRequest :one
insert into compliance_requests (id, project_id, kind, profile_id, external_id, requested_by)
values (@id, @project_id, @kind, @profile_id, @external_id, @requested_by)
returning *;

-- name: ReopenComplianceRequest :execrows
-- Revives a failed erase request so a retry carries out the same row: clears its
-- error, takes it out of its batch and its notice, forgets the tables it was done
-- on, and resets status to 'pending', so the next erasure pass queues every one of
-- its deletes again. Touches no other status: a retry that read the row failed
-- before another revived it, and a pass batched it, must leave it in its batch.
-- Frozen distinct_ids are left intact so the pass reuses them.
update compliance_requests
set status = 'pending', error = null, batch_id = null, first_statement = null,
    statement_count = null, done_tables = '{}', notice_id = null
where id = @id and project_id = @project_id and status = 'failed';
