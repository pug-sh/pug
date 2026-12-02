package affiliates

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/deps/endorsely"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// reportCurrency mirrors billing.Currency, which this package must not import.
// Endorsely's campaign pays commission in it too.
const reportCurrency = "USD"

// Reporter is Endorsely's refer call.
type Reporter interface {
	Refer(ctx context.Context, r endorsely.Referral) (endorsely.Conversion, error)
}

// Payment is one succeeded payment. Amounts are in the currency's smallest unit,
// and Total includes Tax.
type Payment struct {
	ID       string
	PaidAt   time.Time
	Currency string
	Total    int64
	Tax      int64
}

// PaymentReader reads a subscription's payments back from the provider. It lives
// here, not in core/billing, because core/auth imports this package and no
// ingestion path may import billing (billing.md, invariant 1).
type PaymentReader interface {
	// SucceededPaymentIDs lists one subscription's succeeded payments created at or
	// after since.
	SucceededPaymentIDs(ctx context.Context, providerSubID string, since time.Time) ([]string, error)
	FetchPayment(ctx context.Context, paymentID string) (Payment, error)
}

// Report counts what one pass did.
type Report struct {
	LeadsSent    int
	LeadsRefused int
	// LeadsUnknown is the leads whose outcome was not read; each is sent again.
	LeadsUnknown    int
	PaymentsSent    int
	PaymentsRefused int
	PaymentsSkipped int
	// Unknown is the payments waiting for an operator when the pass ended.
	Unknown int64
}

// Pass reports each referral's lead, then sends each payment at most once.
type Pass struct {
	pgW      *pgxpool.Pool
	reporter Reporter
	// Nil when no payments provider is configured: then only leads are reported, and
	// the pass fails while a referred org has a subscription.
	payments PaymentReader
	provider string
}

func NewPass(pgW *pgxpool.Pool, reporter Reporter, payments PaymentReader, provider string) *Pass {
	return &Pass{pgW: pgW, reporter: reporter, payments: payments, provider: provider}
}

// Run fails while any payment is unknown, when a lead went unconfirmed, when
// Endorsely refused something, and when Endorsely could not be used, so a failed
// CronJob is the alarm. A rate limit is not a failure.
func (p *Pass) Run(ctx context.Context) (Report, error) {
	var rep Report
	r, w := dbread.New(p.pgW), dbwrite.New(p.pgW)

	stranded, err := w.MoveAffiliatePayments(ctx, dbwrite.MoveAffiliatePaymentsParams{
		Error:     pgtype.Text{String: "a pass stopped during the call", Valid: true},
		FromState: StateSending,
		ToState:   StateUnknown,
	})
	if err != nil {
		return rep, fmt.Errorf("mark stranded payments unknown: %w", err)
	}
	if stranded > 0 {
		slog.WarnContext(ctx, "payments left mid-call by an earlier pass are now unknown", slog.Int64("payments", stranded))
	}

	err = p.reportLeads(ctx, r, w, &rep)
	if err == nil {
		err = p.reportPayments(ctx, r, &rep)
	}
	if errors.Is(err, endorsely.ErrRateLimited) {
		slog.WarnContext(ctx, "Endorsely rate limit reached; the rest waits for the next pass")
		err = nil
	}
	// Counted on a failed pass too, so its report shows the payment it left unknown.
	unknown, countErr := r.CountAffiliatePaymentsInState(ctx, StateUnknown)
	rep.Unknown = unknown
	if err != nil {
		return rep, err
	}
	if countErr != nil {
		return rep, fmt.Errorf("count unknown payments: %w", countErr)
	}
	if rep.Unknown > 0 {
		return rep, fmt.Errorf("%d affiliate payments may or may not be in Endorsely; see pug affiliates show", rep.Unknown)
	}
	if rep.LeadsUnknown > 0 {
		return rep, fmt.Errorf("%d affiliate leads were not confirmed; each is sent again next pass", rep.LeadsUnknown)
	}
	// Only this pass's refusals: a refused row is never sent again, so each one fails
	// a single pass, and `pug affiliates retry` sends it once the cause is fixed.
	if rep.LeadsRefused+rep.PaymentsRefused > 0 {
		return rep, fmt.Errorf("%d affiliate leads and %d payments were refused by Endorsely; the logs name each, and pug affiliates retry sends them again",
			rep.LeadsRefused, rep.PaymentsRefused)
	}
	return rep, nil
}

// A lead carries no money, so one whose outcome is unknown is sent again next
// pass, and the leads after it still go.
func (p *Pass) reportLeads(ctx context.Context, r *dbread.Queries, w *dbwrite.Queries, rep *Report) error {
	refs, err := r.ListAffiliateReferralsAwaitingLead(ctx)
	if err != nil {
		return fmt.Errorf("list referrals awaiting a lead: %w", err)
	}
	for _, ref := range refs {
		_, err := p.reporter.Refer(ctx, endorsely.Referral{ReferralID: ref.ReferralID, CustomerID: ref.OrgID})
		switch {
		case err == nil:
			if err := w.MarkAffiliateLeadReported(ctx, ref.OrgID); err != nil {
				return fmt.Errorf("mark lead reported: %w", err)
			}
			rep.LeadsSent++
		case errors.Is(err, endorsely.ErrRefused):
			slog.WarnContext(ctx, "Endorsely refused a lead", slog.String("org_id", ref.OrgID), slog.String("reason", err.Error()))
			if err := w.MarkAffiliateLeadRefused(ctx, dbwrite.MarkAffiliateLeadRefusedParams{
				LeadError: pgtype.Text{String: err.Error(), Valid: true},
				OrgID:     ref.OrgID,
			}); err != nil {
				return fmt.Errorf("mark lead refused: %w", err)
			}
			rep.LeadsRefused++
		case errors.Is(err, endorsely.ErrNotRecorded):
			return fmt.Errorf("stopped reporting: %w", err)
		default:
			slog.WarnContext(ctx, "Endorsely did not confirm a lead; it is sent again next pass",
				slog.String("org_id", ref.OrgID), slog.String("reason", err.Error()))
			rep.LeadsUnknown++
		}
	}
	return nil
}

func (p *Pass) reportPayments(ctx context.Context, r *dbread.Queries, rep *Report) error {
	if p.payments == nil {
		n, err := r.CountAffiliateReferralsWithLeadAndSubscription(ctx)
		if err != nil {
			return fmt.Errorf("count referred orgs with a subscription: %w", err)
		}
		if n > 0 {
			return fmt.Errorf("%d referred orgs have subscriptions, but no payments provider is configured to read their payments", n)
		}
		slog.InfoContext(ctx, "no payments provider; only leads are reported")
		return nil
	}
	// Each unknown costs an operator a lookup, so one at a time.
	unknown, err := r.CountAffiliatePaymentsInState(ctx, StateUnknown)
	if err != nil {
		return fmt.Errorf("count unknown payments: %w", err)
	}
	if unknown > 0 {
		slog.WarnContext(ctx, "no payments are reported while one is unknown", slog.Int64("unknown", unknown))
		return nil
	}
	refs, err := r.ListAffiliateReferralsWithLead(ctx)
	if err != nil {
		return fmt.Errorf("list referrals with a lead: %w", err)
	}
	for _, ref := range refs {
		if err := p.reportOrgPayments(ctx, r, ref, rep); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pass) reportOrgPayments(ctx context.Context, r *dbread.Queries, ref dbread.ListAffiliateReferralsWithLeadRow, rep *Report) error {
	subs, err := r.ListBillingSubscriptionIDsByOrgID(ctx, dbread.ListBillingSubscriptionIDsByOrgIDParams{OrgID: ref.OrgID, Provider: p.provider})
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	if len(subs) == 0 {
		return nil
	}
	ids, err := r.ListAffiliatePaymentIDsByOrgID(ctx, dbread.ListAffiliatePaymentIDsByOrgIDParams{OrgID: ref.OrgID, Provider: p.provider})
	if err != nil {
		return fmt.Errorf("list reported payments: %w", err)
	}
	known := make(map[string]bool, len(ids))
	for _, id := range ids {
		known[id] = true
	}
	for _, sub := range subs {
		paid, err := p.payments.SucceededPaymentIDs(ctx, sub, ref.CreateTime.Time)
		if err != nil {
			return fmt.Errorf("list payments of %s: %w", sub, err)
		}
		for _, id := range paid {
			if known[id] {
				continue
			}
			known[id] = true
			if err := p.reportPayment(ctx, ref, id, rep); err != nil {
				return err
			}
		}
	}
	return nil
}

// reportPayment claims the payment with a committed row before the call, so no
// pass sends it twice.
func (p *Pass) reportPayment(ctx context.Context, ref dbread.ListAffiliateReferralsWithLeadRow, paymentID string, rep *Report) error {
	pay, err := p.payments.FetchPayment(ctx, paymentID)
	if err != nil {
		return fmt.Errorf("read payment %s: %w", paymentID, err)
	}
	w := dbwrite.New(p.pgW)
	amount := pay.Total - pay.Tax
	row := dbwrite.CreateAffiliatePaymentParams{
		AmountCents:       amount,
		Currency:          pay.Currency,
		OrgID:             ref.OrgID,
		PaidAt:            pgtype.Timestamptz{Time: pay.PaidAt, Valid: true},
		Provider:          p.provider,
		ProviderPaymentID: paymentID,
		ReferralID:        ref.ReferralID,
		State:             StateSending,
	}
	switch {
	case pay.Currency != reportCurrency:
		row.State, row.Error = StateSkipped, pgtype.Text{String: "paid in " + pay.Currency, Valid: true}
	case amount <= 0:
		row.State, row.Error = StateSkipped, pgtype.Text{String: "nothing paid before tax", Valid: true}
	}
	claimed, err := w.CreateAffiliatePayment(ctx, row)
	if err != nil {
		return fmt.Errorf("claim payment %s: %w", paymentID, err)
	}
	if claimed == 0 {
		return nil
	}
	if row.State == StateSkipped {
		rep.PaymentsSkipped++
		return nil
	}

	conv, referErr := p.reporter.Refer(ctx, endorsely.Referral{ReferralID: ref.ReferralID, CustomerID: ref.OrgID, AmountCents: amount})

	// Detached, so a pass cancelled during the call still records its outcome.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	done := dbwrite.FinishAffiliatePaymentParams{
		FromState:         StateSending,
		Provider:          p.provider,
		ProviderPaymentID: paymentID,
	}
	switch {
	case referErr == nil:
		done.ToState = StateSent
		done.EndorselyID = pgtype.Text{String: conv.ID, Valid: conv.ID != ""}
		if conv.CommissionCents != nil {
			done.CommissionCents = pgtype.Int8{Int64: *conv.CommissionCents, Valid: true}
		}
		rep.PaymentsSent++
	case errors.Is(referErr, endorsely.ErrRefused):
		slog.WarnContext(ctx, "Endorsely refused a payment", slog.String("org_id", ref.OrgID),
			slog.String("payment_id", paymentID), slog.String("reason", referErr.Error()))
		done.ToState, done.Error = StateRefused, pgtype.Text{String: referErr.Error(), Valid: true}
		rep.PaymentsRefused++
	case errors.Is(referErr, endorsely.ErrNotRecorded):
		if _, err := w.DeleteAffiliatePayment(wctx, dbwrite.DeleteAffiliatePaymentParams{
			Provider: p.provider, ProviderPaymentID: paymentID, State: StateSending,
		}); err != nil {
			return fmt.Errorf("release payment %s: %w", paymentID, err)
		}
		return fmt.Errorf("stopped reporting: %w", referErr)
	default:
		done.ToState, done.Error = StateUnknown, pgtype.Text{String: referErr.Error(), Valid: true}
	}
	if _, err := w.FinishAffiliatePayment(wctx, done); err != nil {
		return fmt.Errorf("record payment %s as %s: %w", paymentID, done.ToState, err)
	}
	if done.ToState == StateUnknown {
		return fmt.Errorf("payment %s may or may not be in Endorsely: %w", paymentID, referErr)
	}
	return nil
}
