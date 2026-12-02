-- name: CreateAffiliateReferral :execrows
-- An org keeps its first referral, and an org that has ever subscribed takes none.
insert into affiliate_referrals (customer_id, org_id, referral_id, source)
select @customer_id::text, @org_id::text, @referral_id::text, @source::text
where not exists (select 1 from billing_subscriptions where org_id = @org_id::text)
on conflict (org_id) do nothing;

-- name: MarkAffiliateLeadReported :exec
update affiliate_referrals set lead_reported_at = now() where org_id = @org_id;

-- name: MarkAffiliateLeadRefused :exec
update affiliate_referrals set lead_error = @lead_error where org_id = @org_id;

-- name: ClearAffiliateLeadErrors :execrows
update affiliate_referrals set lead_error = null where lead_error is not null;

-- name: CreateAffiliatePayment :execrows
-- Claims a released payment's row again, and nothing when the payment has any
-- other row.
insert into affiliate_payments (
  amount_cents, currency, error, org_id, paid_at, provider, provider_payment_id, referral_id, state
) values (
  @amount_cents, @currency, @error, @org_id, @paid_at, @provider, @provider_payment_id, @referral_id, @state
)
on conflict (provider, provider_payment_id) do update
set amount_cents = excluded.amount_cents, currency = excluded.currency, error = excluded.error,
  paid_at = excluded.paid_at, referral_id = excluded.referral_id, state = excluded.state
where affiliate_payments.state = 'released';

-- name: FinishAffiliatePayment :execrows
update affiliate_payments
set commission_cents = @commission_cents, endorsely_id = @endorsely_id, error = @error, state = @to_state
where provider = @provider and provider_payment_id = @provider_payment_id and state = @from_state;

-- name: ResolveAffiliatePayment :execrows
update affiliate_payments set resolved_by = @resolved_by::text, state = @to_state
where provider = @provider and provider_payment_id = @provider_payment_id and state = @from_state;

-- name: DeleteAffiliatePayment :execrows
delete from affiliate_payments
where provider = @provider and provider_payment_id = @provider_payment_id and state = @state;

-- name: DeleteAffiliatePaymentsInState :execrows
delete from affiliate_payments where state = @state;

-- name: MoveAffiliatePayments :execrows
update affiliate_payments set error = @error, state = @to_state where state = @from_state;
