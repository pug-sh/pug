-- name: ListAffiliateReferralsAwaitingLead :many
select org_id, referral_id from affiliate_referrals
where lead_reported_at is null and lead_error is null
order by create_time;

-- name: ListAffiliateReferralsWithLead :many
select create_time, org_id, referral_id from affiliate_referrals
where lead_reported_at is not null
order by create_time;

-- name: ListAffiliatePaymentIDsByOrgID :many
-- A released payment is left out, so the pass sends it again.
select provider_payment_id from affiliate_payments
where org_id = @org_id and provider = @provider and state <> 'released';

-- name: ListBillingSubscriptionIDsByOrgID :many
select provider_sub_id from billing_subscriptions
where org_id = @org_id and provider = @provider
order by create_time;

-- name: CountAffiliateReferralsWithLeadAndSubscription :one
-- The orgs whose payments a pass reads, whichever provider holds the subscription.
select count(*) from affiliate_referrals r
where r.lead_reported_at is not null
  and exists (select 1 from billing_subscriptions s where s.org_id = r.org_id);

-- name: CountAffiliatePaymentsInState :one
select count(*) from affiliate_payments where state = @state;

-- name: GetAffiliateReferralByOrgID :one
select r.create_time, r.customer_id, c.email as customer_email, r.lead_error,
  r.lead_reported_at, r.org_id, r.referral_id, r.source
from affiliate_referrals r
left join customers c on c.id = r.customer_id
where r.org_id = @org_id;

-- name: ListAffiliatePaymentsByOrgID :many
select * from affiliate_payments where org_id = @org_id order by paid_at;

-- name: ListAffiliatePaymentsInState :many
select * from affiliate_payments where state = @state order by paid_at;

-- name: ListAffiliatePaymentsByProviderPaymentID :many
select * from affiliate_payments where provider_payment_id = @provider_payment_id;
