-- name: GetAppClaim :one
select sqlc.embed(c), statement_timestamp()::timestamptz as checked_at
from app_verification_claims c
join projects p on p.id = c.project_id
where c.project_id = @project_id and c.id = @id
  and p.org_id = @org_id and p.deletion_time is null;

-- name: GetActiveAppClaim :one
select * from app_verification_claims
where project_id = @project_id and provider = @provider and app_id = @app_id
  and state in ('pending_verifier', 'awaiting_store_access', 'verified');

-- name: ListAppClaims :many
select sqlc.embed(c), statement_timestamp()::timestamptz as checked_at
from app_verification_claims c
join projects p on p.id = c.project_id
where c.project_id = @project_id and p.org_id = @org_id and p.deletion_time is null
  and (@after_id::text = '' or c.id < @after_id::char(20))
order by c.id desc
limit @page_limit;
