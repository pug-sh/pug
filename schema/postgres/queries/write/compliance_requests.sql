-- name: CreateComplianceRequest :one
insert into compliance_requests (id, project_id, kind, profile_id, external_id, requested_by)
values (@id, @project_id, @kind, @profile_id, @external_id, @requested_by)
returning *;

-- name: ReopenComplianceRequest :execrows
-- Revives a non-completed erase request so a retry carries out the same row:
-- clears any prior error, takes it out of its batch and its notice, forgets the
-- tables it was done on, and resets status to 'pending', so the next erasure pass
-- queues every one of its deletes again. Never touches a 'completed' row. Frozen
-- distinct_ids are left intact so the pass reuses them.
update compliance_requests
set status = 'pending', error = null, batch_id = null, first_statement = null,
    statement_count = null, done_tables = '{}', notice_id = null
where id = @id and project_id = @project_id and status <> 'completed';
