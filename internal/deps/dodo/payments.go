package dodo

import (
	"context"
	"encoding/json"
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

// The types of the messages that say how a payment went. The others are about one that is on its way or was called off.
const (
	PaymentSucceeded = "payment.succeeded"
	PaymentFailed    = "payment.failed"
)

// PaymentMessage is what such a message says of the payment.
type PaymentMessage struct {
	PaymentID      string    `json:"payment_id"`
	SubscriptionID string    `json:"subscription_id"` // the provider's id, or empty without a subscription
	CreatedAt      time.Time `json:"created_at"`
	Currency       string    `json:"currency"`
	TotalAmount    int64     `json:"total_amount"` // with the tax, in the currency's smallest unit
	Tax            *int64    `json:"tax"`          // nil if nobody knows it
	ErrorCode      *string   `json:"error_code"`   // why it failed, or nil
}

// DecodePayment reads a stored message about a payment. Normalize passes these over, since they change no subscription.
func DecodePayment(raw []byte) (PaymentMessage, error) {
	env, err := decodeEnvelope(raw)
	if err != nil {
		return PaymentMessage{}, err
	}
	var p PaymentMessage
	if err := json.Unmarshal(env.Data, &p); err != nil {
		return PaymentMessage{}, fmt.Errorf("dodo: decode payment payload: %w", err)
	}
	if p.PaymentID == "" || p.CreatedAt.IsZero() {
		return PaymentMessage{}, errors.New("dodo: payment payload has no id or no time")
	}
	return p, nil
}
