-- +goose Up
-- How many session replay recordings an org may make per usage period, set by an
-- operator with `pug billing set --recordings`. Where billing is on, an org with
-- no limit can't record at all, which keeps Pug Cloud's volume bounded until
-- recordings are priced. It stands alone like retention_days_override: no contract
-- gates it, and `pug billing clear` removes it with the row. Checked > 0 like the
-- other overrides, so 0 can't be a stored value.
alter table billing_entitlements
  add column recordings_monthly_limit bigint
    constraint billing_entitlements_recordings_limit_check check (recordings_monthly_limit > 0);
alter table billing_entitlement_history
  add column recordings_monthly_limit bigint
    constraint billing_entitlement_history_recordings_limit_check check (recordings_monthly_limit > 0);

-- A clear's snapshot carries no values, the new one included.
alter table billing_entitlement_history
  drop constraint billing_entitlement_history_deletion_is_empty;
alter table billing_entitlement_history
  add constraint billing_entitlement_history_deletion_is_empty
    check (plan_slug is not null
      or (anchor_day is null and base_plan_slug is null and contract_ends_at is null
          and display_name_override is null and included_events_override is null
          and provider_product_id is null and recordings_monthly_limit is null
          and retention_days_override is null and trial_ends_at is null));

-- +goose Down
alter table billing_entitlement_history
  drop constraint billing_entitlement_history_deletion_is_empty;
alter table billing_entitlement_history
  add constraint billing_entitlement_history_deletion_is_empty
    check (plan_slug is not null
      or (anchor_day is null and base_plan_slug is null and contract_ends_at is null
          and display_name_override is null and included_events_override is null
          and provider_product_id is null and retention_days_override is null
          and trial_ends_at is null));
alter table billing_entitlement_history drop column recordings_monthly_limit;
alter table billing_entitlements drop column recordings_monthly_limit;
