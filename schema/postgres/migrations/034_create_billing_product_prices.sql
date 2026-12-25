-- +goose Up
-- Each usage product's price as the meter pass last read it from the provider, which
-- GetBillingStatus prices a period's stated tiers at. The provider bills at its own
-- copy, and a reprice is a new product. One writer: internal/core/billing/meter.
create table billing_product_prices (
  create_time timestamptz not null default now(),
  fixed_fee_cents bigint not null
    constraint billing_product_prices_fee_check check (fixed_fee_cents >= 0),
  provider_product_id text primary key
    constraint billing_product_prices_product_check check (provider_product_id <> ''),
  -- Cents per event, one per tier in tier order.
  tier_rates numeric[] not null
    constraint billing_product_prices_rates_check
      check (cardinality(tier_rates) >= 1 and array_position(tier_rates, null) is null
        and 0 <= all(tier_rates)),
  update_time timestamptz not null default now()
);

create trigger update_timestamp before
update on billing_product_prices for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table if exists billing_product_prices;
