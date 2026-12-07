-- name: GetAppClaimAdminForShare :one
select customer_id from org_members
where org_id = @org_id and customer_id = @customer_id and role = 'ORG_ROLE_ADMIN'
for share;

-- name: GetAppClaimForUpdate :one
select sqlc.embed(app_verification_claims), statement_timestamp()::timestamptz as checked_at
from app_verification_claims
where project_id = @project_id and id = @id
for update;

-- name: CreateAppClaim :one
insert into app_verification_claims (id, project_id, provider, app_id, created_by)
values (@id, @project_id, @provider, @app_id, @created_by)
returning *;

-- name: ExpireAppClaimsForApp :exec
update app_verification_claims
set state = 'expired'
where project_id = @project_id and provider = @provider and app_id = @app_id
  and state in ('pending_verifier', 'awaiting_store_access') and expires_at <= statement_timestamp();

-- name: ReserveAppVerifier :execrows
insert into app_verification_verifiers (provider, kind, discriminator)
values (@provider, @kind, @discriminator)
on conflict do nothing;

-- name: AssignAppClaimVerifier :one
update app_verification_claims
set state = 'awaiting_store_access', invite_email = @invite_email,
    google_account_id = @google_account_id, assigned_by = @assigned_by
where project_id = @project_id and id = @id
  and state = 'pending_verifier' and expires_at > clock_timestamp()
returning *;

-- name: BindAppClaimAppleKey :one
update app_verification_claims
set apple_key_id = @apple_key_id, apple_key_bound_by = @apple_key_bound_by
where project_id = @project_id and id = @id and provider = 'app_store_connect'
  and state = 'awaiting_store_access' and apple_key_id is null and expires_at > clock_timestamp()
returning *;

-- name: VerifyAppClaim :one
update app_verification_claims
set state = 'verified', verified_at = clock_timestamp(), verified_by = @verified_by,
    bundle_id = @bundle_id
where project_id = @project_id and id = @id
  and state = 'awaiting_store_access' and expires_at > clock_timestamp()
returning *;

-- name: RevokeAppClaim :one
update app_verification_claims
set state = 'revoked', revoked_at = clock_timestamp(), revoked_by = @revoked_by
where project_id = @project_id and id = @id
  and state in ('pending_verifier', 'awaiting_store_access', 'verified')
  and (state = 'verified' or expires_at > clock_timestamp())
returning *;

-- name: RevokeAppClaimsByProjectID :exec
update app_verification_claims
set state = 'revoked', revoked_at = clock_timestamp(), revoked_by = @revoked_by
where project_id = @project_id
  and state in ('pending_verifier', 'awaiting_store_access', 'verified')
  and (state = 'verified' or expires_at > clock_timestamp());
