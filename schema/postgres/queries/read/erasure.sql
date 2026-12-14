-- name: ListPendingEraseRequests :many
-- The erase requests the pass freezes next, oldest first. frozen says the request
-- has its identifiers already, as a reopened one does.
select id, project_id, profile_id, external_id, distinct_ids,
  (distinct_ids is not null)::boolean as frozen
from compliance_requests
where kind = 'erase' and status = 'pending'
order by requested_at, id
limit @row_limit;
