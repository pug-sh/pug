-- +goose Up
-- The affiliate referral each org arrived with, and every payment reported for it.
create table affiliate_referrals (
  create_time timestamptz not null default now(),
  -- Who signed up or opened the checkout, for reviewing self-referrals.
  customer_id char(20) references customers(id) on delete set null,
  -- Endorsely refused the lead. No payment is reported until `pug affiliates retry`.
  lead_error text,
  lead_reported_at timestamptz,
  org_id char(20) primary key references orgs(id) on delete cascade,
  referral_id varchar(64) not null
    constraint affiliate_referrals_referral_id_check check (referral_id <> ''),
  -- signup or checkout.
  source varchar(16) not null,
  update_time timestamptz not null default now()
);

create index affiliate_referrals_customer_id_idx on affiliate_referrals (customer_id);

create trigger update_timestamp before
update on affiliate_referrals for each row execute procedure moddatetime(update_time);

create table affiliate_payments (
  -- Before tax, in the currency's smallest unit.
  amount_cents bigint not null,
  commission_cents bigint,
  create_time timestamptz not null default now(),
  currency varchar(3) not null,
  -- Endorsely's conversion id.
  endorsely_id text,
  error text,
  org_id char(20) not null references orgs(id) on delete cascade,
  paid_at timestamptz not null,
  provider text not null
    constraint affiliate_payments_provider_check check (provider <> ''),
  provider_payment_id text not null
    constraint affiliate_payments_provider_payment_id_check check (provider_payment_id <> ''),
  referral_id varchar(64) not null,
  -- The operator who settled the payment while it was unknown.
  resolved_by text,
  -- sending, sent, refused, skipped, unknown or released.
  state varchar(16) not null,
  update_time timestamptz not null default now(),

  primary key (provider, provider_payment_id)
);

create index affiliate_payments_org_id_idx on affiliate_payments (org_id);

create trigger update_timestamp before
update on affiliate_payments for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table if exists affiliate_payments;
drop table if exists affiliate_referrals;
