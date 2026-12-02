// Package affiliates records the affiliate referral an org arrived with and reports
// its sign-up and payments to Endorsely. It is the only writer of
// affiliate_referrals and affiliate_payments.
package affiliates

import (
	"context"
	"log/slog"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	SourceSignup   = "signup"
	SourceCheckout = "checkout"
)

const (
	StateSending = "sending"
	StateSent    = "sent"
	StateRefused = "refused"
	StateSkipped = "skipped"
	StateUnknown = "unknown"
	// StateReleased is an unknown payment an operator did not find in Endorsely:
	// the next pass sends it again.
	StateReleased = "released"
)

// Endorsely documents no format for its referral ids, so anything outside this is
// dropped rather than refused.
var referralShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Service is the program's switch at the server: a nil *Service is the program off.
type Service struct {
	pgW *pgxpool.Pool
}

func NewService(pgW *pgxpool.Pool) *Service {
	return &Service{pgW: pgW}
}

// Referral returns raw when the program is on and raw is shaped like a referral
// id, and "" otherwise.
func (s *Service) Referral(raw string) string {
	if s == nil || !referralShape.MatchString(raw) {
		return ""
	}
	return raw
}

// AttributeAtCheckout gives an org the referral unless it has one or has ever had a
// subscription. A failure is logged and never returned: it must not block a checkout.
func (s *Service) AttributeAtCheckout(ctx context.Context, orgID, customerID, raw string) {
	referral := s.Referral(raw)
	if referral == "" {
		return
	}
	n, err := dbwrite.New(s.pgW).CreateAffiliateReferral(ctx, dbwrite.CreateAffiliateReferralParams{
		CustomerID: customerID,
		OrgID:      orgID,
		ReferralID: referral,
		Source:     SourceCheckout,
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to store an affiliate referral at checkout", slogx.Error(err), slog.String("org_id", orgID))
		telemetry.RecordError(ctx, err)
		return
	}
	if n > 0 {
		slog.InfoContext(ctx, "affiliate referral stored", slog.String("org_id", orgID), slog.String("source", SourceCheckout))
	}
}

// StoreInTx gives a new org its referral, inside the transaction that creates it.
func StoreInTx(ctx context.Context, w *dbwrite.Queries, orgID, customerID, referral string) error {
	if !referralShape.MatchString(referral) {
		return nil
	}
	if _, err := w.CreateAffiliateReferral(ctx, dbwrite.CreateAffiliateReferralParams{
		CustomerID: customerID,
		OrgID:      orgID,
		ReferralID: referral,
		Source:     SourceSignup,
	}); err != nil {
		slog.ErrorContext(ctx, "failed to store an affiliate referral at sign-up", slogx.Error(err), slog.String("org_id", orgID))
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}
