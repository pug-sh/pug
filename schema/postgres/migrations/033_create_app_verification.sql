-- +goose Up
create table app_verification_claims (
  id char(20) primary key,
  project_id char(20) not null references projects(id) on delete cascade,
  provider text not null check (provider in ('google_play', 'app_store_connect')),
  app_id text not null,
  state text not null default 'pending_verifier'
    check (state in ('pending_verifier', 'awaiting_store_access', 'verified', 'expired', 'revoked')),
  create_time timestamptz not null default clock_timestamp(),
  expires_at timestamptz not null default (clock_timestamp() + interval '168 hours'),
  created_by text not null,
  invite_email text,
  google_account_id text,
  apple_key_id text,
  assigned_by text,
  apple_key_bound_by text,
  verified_at timestamptz,
  verified_by text,
  bundle_id text,
  revoked_at timestamptz,
  revoked_by text
);

create index app_verification_claims_project_id_id_idx
  on app_verification_claims (project_id, id desc);

create unique index app_verification_claims_active_project_app_idx
  on app_verification_claims (project_id, provider, app_id)
  where state in ('pending_verifier', 'awaiting_store_access', 'verified');

create unique index app_verification_claims_verified_app_idx
  on app_verification_claims (provider, app_id)
  where state = 'verified';

-- Reservations survive claim and project purge. The digest keeps the
-- discriminator without retaining an invitation address or a project link.
create table app_verification_verifiers (
  provider text not null check (provider in ('google_play', 'app_store_connect')),
  kind text not null check (kind in ('invite_email', 'google_account_id', 'apple_key_id')),
  discriminator text not null,
  primary key (provider, kind, discriminator)
);

-- +goose Down
drop table app_verification_verifiers;
drop table app_verification_claims;
