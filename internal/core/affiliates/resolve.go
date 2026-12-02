package affiliates

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

var (
	ErrPaymentNotFound   = errors.New("affiliates: no reported payment has that id")
	ErrPaymentNotUnknown = errors.New("affiliates: that payment's outcome is already known")
)

// Resolve settles an unknown payment after an operator looked for it in Endorsely:
// sent when it is there, and otherwise released, so the next pass sends it. The
// row keeps the actor.
func Resolve(ctx context.Context, pgW *pgxpool.Pool, providerPaymentID string, sent bool, actor string) (dbread.AffiliatePayment, error) {
	rows, err := dbread.New(pgW).ListAffiliatePaymentsByProviderPaymentID(ctx, providerPaymentID)
	if err != nil {
		return dbread.AffiliatePayment{}, err
	}
	switch {
	case len(rows) == 0:
		return dbread.AffiliatePayment{}, ErrPaymentNotFound
	case len(rows) > 1:
		return dbread.AffiliatePayment{}, fmt.Errorf("affiliates: %d providers have a payment %s", len(rows), providerPaymentID)
	case rows[0].State != StateUnknown:
		return rows[0], ErrPaymentNotUnknown
	}
	row := rows[0]
	to := StateReleased
	if sent {
		to = StateSent
	}
	n, err := dbwrite.New(pgW).ResolveAffiliatePayment(ctx, dbwrite.ResolveAffiliatePaymentParams{
		FromState:         StateUnknown,
		Provider:          row.Provider,
		ProviderPaymentID: row.ProviderPaymentID,
		ResolvedBy:        actor,
		ToState:           to,
	})
	if err != nil {
		return row, err
	}
	if n == 0 {
		return row, ErrPaymentNotUnknown
	}
	return row, nil
}

// RetryRefused releases every refused lead and payment for the next pass to send
// again. A refusal recorded nothing in Endorsely, so this cannot pay twice.
func RetryRefused(ctx context.Context, pgW *pgxpool.Pool) (leads, payments int64, err error) {
	w := dbwrite.New(pgW)
	if leads, err = w.ClearAffiliateLeadErrors(ctx); err != nil {
		return 0, 0, err
	}
	payments, err = w.DeleteAffiliatePaymentsInState(ctx, StateRefused)
	return leads, payments, err
}
