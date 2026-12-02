package dodo

import (
	"context"
	"errors"
	"fmt"
	"time"

	dodopayments "github.com/dodopayments/dodopayments-go"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
)

var _ corebilling.PaymentReader = (*Client)(nil)

func (c *Client) SucceededPaymentIDs(ctx context.Context, providerSubID string, since time.Time) ([]string, error) {
	// Page 0 named explicitly, as in VerifyMetering, or the SDK's pager skips a page.
	iter := c.api.Payments.ListAutoPaging(ctx, dodopayments.PaymentListParams{
		SubscriptionID: dodopayments.F(providerSubID),
		Status:         dodopayments.F(dodopayments.PaymentListParamsStatusSucceeded),
		CreatedAtGte:   dodopayments.F(since),
		PageNumber:     dodopayments.F(int64(0)),
		PageSize:       dodopayments.F(int64(100)),
	})
	var ids []string
	for iter.Next() {
		ids = append(ids, iter.Current().PaymentID)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("dodo: list payments: %w", err)
	}
	return ids, nil
}

// FetchPayment reads one payment whole: a listed payment carries no tax.
func (c *Client) FetchPayment(ctx context.Context, paymentID string) (corebilling.Payment, error) {
	p, err := c.api.Payments.Get(ctx, paymentID)
	if err != nil {
		return corebilling.Payment{}, fmt.Errorf("dodo: get payment: %w", err)
	}
	// The SDK reads a null tax as 0. Dodo sends null on a $0 card update, where 0 is
	// true; on a charge the tax would be unknown, not zero.
	if p.JSON.Tax.IsNull() && p.TotalAmount > 0 {
		return corebilling.Payment{}, errors.New("dodo: payment has a total but no tax")
	}
	return corebilling.Payment{
		ID:       p.PaymentID,
		PaidAt:   p.CreatedAt,
		Currency: string(p.Currency),
		Total:    p.TotalAmount,
		Tax:      p.Tax,
	}, nil
}
