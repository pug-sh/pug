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

-- name: ListErasuresCoveringChunks :many
-- The erasures that may cover session replay chunks of these projects, the oldest of
-- which arrived at received_at. One covers a chunk of a person it names, or of a session
-- it erased, while it is open, or when it completed at or after the chunk arrived. A
-- failed request covers nothing: its re-drive finds the chunks' rows. Nor does a pending
-- one whose identifiers aren't frozen yet (distinct_ids null): it looks for rows after
-- the freeze.
select id, project_id, distinct_ids, session_ids, completed_at, (status <> 'completed')::boolean as open
from compliance_requests
where project_id = any(@project_ids::text[])
  and kind = 'erase'
  and distinct_ids is not null
  and (status in ('pending', 'processing')
    or (status = 'completed' and completed_at >= @received_at::timestamptz));

-- name: ListErasuresOfPeople :many
-- The erasures that name one of these people, open or completed. One that isn't frozen yet
-- (distinct_ids null) names its person only by the ids it was made with. A failed request
-- covers nothing, as above.
select c.project_id::text as project_id, p.person::text as person, (c.status <> 'completed')::boolean as open, c.completed_at
from compliance_requests c
cross join lateral unnest(coalesce(c.distinct_ids, '{}') || array[c.profile_id, c.external_id]) as p(person)
where c.project_id = any(@project_ids::char(20)[])
  and c.kind = 'erase'
  and c.status in ('pending', 'processing', 'completed')
  and p.person = any(@people::text[]);
