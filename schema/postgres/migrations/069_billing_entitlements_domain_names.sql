-- +goose Up
-- An operator's yes to an org that pays for nothing: it may add names on its own
-- domains, which otherwise come with a subscription. `pug billing set --domain-names`.
alter table billing_entitlements add column domain_names boolean not null default false;
alter table billing_entitlement_history add column domain_names boolean not null default false;

-- A clear's snapshot carries no values, the new one included.
alter table billing_entitlement_history
  drop constraint billing_entitlement_history_deletion_is_empty;
alter table billing_entitlement_history
  add constraint billing_entitlement_history_deletion_is_empty
    check (plan_slug is not null
      or (anchor_day is null and base_plan_slug is null and contract_ends_at is null
          and display_name_override is null and not domain_names and included_events_override is null
          and provider_product_id is null and recordings_monthly_limit is null
          and recordings_retention_days is null and retention_days_override is null
          and trial_ends_at is null));

-- +goose Down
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
alter table billing_entitlement_history drop column domain_names;
alter table billing_entitlements drop column domain_names;
