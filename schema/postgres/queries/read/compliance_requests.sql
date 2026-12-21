-- name: GetEraseRequestByID :one
-- Erase-path load. Scoped to kind = 'erase' so the erasure executor and the
-- erasure-status RPC structurally cannot load (and the executor cannot hard-delete
-- against) an 'export' row once the unified ledger holds both kinds: an export row
-- simply reads as not-found here. Export gets its own GetExportRequestByID.
select * from compliance_requests
where id = @id and project_id = @project_id and kind = 'erase';

-- name: GetReopenableComplianceRequest :one
-- Idempotency: the most recent non-completed request for a data subject,
-- matched by whichever identifier the caller holds. Lets a retried erasure reuse
-- the existing ledger row (reviving a 'failed' one) instead of inserting a
-- duplicate.
-- A 'completed' request is excluded so a genuinely new erasure (e.g. data
-- re-arrived under the same id) starts a fresh row.
select * from compliance_requests
where project_id = @project_id
  and kind = @kind
  and status <> 'completed'
  and (
    (@profile_id::text <> '' and profile_id::text = @profile_id::text)
    or (@external_id::text <> '' and external_id = @external_id::text)
  )
order by requested_at desc
limit 1;

-- name: CountOpenEraseRequests :one
-- A project's erase requests the erasure pass has yet to finish.
select count(*)
from compliance_requests
where project_id = @project_id and kind = 'erase' and status in ('pending', 'processing');
