-- +goose Up
-- How many days an org's session replay recordings are kept, set by an operator with
-- `pug billing set --recordings-days`. No value is 30 days, which is also the least:
-- a usage period's recordings are counted back from the recordings themselves.
alter table billing_entitlements
  add column recordings_retention_days bigint
    constraint billing_entitlements_recordings_days_check check (recordings_retention_days >= 30);
alter table billing_entitlement_history
  add column recordings_retention_days bigint
    constraint billing_entitlement_history_recordings_days_check check (recordings_retention_days >= 30);

-- A clear's snapshot carries no values, the new one included.
alter table billing_entitlement_history
  drop constraint billing_entitlement_history_deletion_is_empty;
alter table billing_entitlement_history
  add constraint billing_entitlement_history_deletion_is_empty
    check (plan_slug is not null
      or (anchor_day is null and base_plan_slug is null and contract_ends_at is null
          and display_name_override is null and included_events_override is null
          and provider_product_id is null and recordings_monthly_limit is null
          and recordings_retention_days is null and retention_days_override is null
          and trial_ends_at is null));

-- The days an org's recordings are deleted after, and fewer days that wait to replace
-- them, beside the same for its events. Unlike the events' own, a length is always
-- set, and a shorter one never waits for an operator.
alter table retention_state
  add column recording_days bigint not null default 30
    constraint retention_state_recording_days_check check (recording_days >= 30),
  add column recording_pending_days bigint
    constraint retention_state_recording_pending_days_check check (recording_pending_days >= 30),
  add column recording_pending_since timestamptz,
  add constraint retention_state_recording_pending_check
    check ((recording_pending_days is null) = (recording_pending_since is null));

-- +goose Down
alter table retention_state
  drop constraint retention_state_recording_pending_check,
  drop column recording_pending_since,
  drop column recording_pending_days,
  drop column recording_days;
alter table billing_entitlement_history
  drop constraint billing_entitlement_history_deletion_is_empty;
alter table billing_entitlement_history
  add constraint billing_entitlement_history_deletion_is_empty
    check (plan_slug is not null
      or (anchor_day is null and base_plan_slug is null and contract_ends_at is null
          and display_name_override is null and included_events_override is null
          and provider_product_id is null and recordings_monthly_limit is null
          and retention_days_override is null and trial_ends_at is null));
alter table billing_entitlement_history drop column recordings_retention_days;
alter table billing_entitlements drop column recordings_retention_days;
