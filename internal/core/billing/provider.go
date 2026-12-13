// Package billing is the seam between pug and a merchant of record: the
// PaymentProvider and UsageMeter ports, the vocabulary a delivery is normalized
// into, and the wiring that names a provider, beside Config, the
// PUG_BILLING_ENABLED switch every billing binary reads. It does no I/O, and its
// only rules are the vocabulary's own, such as past_due counting as live; that is
// what lets the payment adapter in internal/deps import it and nothing else in
// core, which depguard holds it to.
//
// What an org is entitled to send lives in ./entitlement; the subscription lifecycle
// that buys it lives in ./subscription; the pass that states usage to the provider's
// meters lives in ./meter.
package billing

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// The errors an adapter must return; every other provider fault is its own.
var (
	// ErrUndecodable is a delivery that VERIFIED and still will not decode. Kept apart
	// from a signature failure so it is retried and recorded, not answered 401.
	ErrUndecodable = errors.New("billing: webhook body cannot be decoded")
	// ErrCheckoutFailed is a checkout the provider says will not settle. Distinct
	// from a zero event ("not yet"), or a decline reads as a slow payment forever.
	ErrCheckoutFailed = errors.New("billing: this checkout did not complete")
	// ErrSubscriptionNotFound is a subscription the provider no longer knows: a
	// finding for the reconcile pass, not a read failure worth retrying every run.
	ErrSubscriptionNotFound = errors.New("billing: the provider does not know this subscription")
	// ErrMeteringMisconfigured is VerifyMetering having read the provider and found it
	// would bill a statement wrongly. Kept apart from a failed read, or an outage
	// reports every product it could not reach as misconfigured.
	ErrMeteringMisconfigured = errors.New("billing: the provider's metering is misconfigured")
)

// PaymentProvider is the seam's money half; UsageMeter, below, is its metering
// half. Nothing else in this slice imports a provider package. The payload is
// deliberately not abstracted: a common payload schema across providers cannot be
// maintained.
type PaymentProvider interface {
	WebhookVerifier

	// Normalize maps one verified delivery onto pug's vocabulary. A zero
	// SubscriptionEvent means "store, mark processed, ignore".
	Normalize(Delivery) (SubscriptionEvent, error)

	// CreateCheckoutSession returns the session's id alongside the buyer's URL. The
	// id is what ConfirmCheckout re-reads by; an empty one leaves only the webhook.
	CreateCheckoutSession(ctx context.Context, in CheckoutInput) (sessionID, checkoutURL string, err error)
	CreatePortalSession(ctx context.Context, customerID string) (string, error)
	// FetchSubscription re-reads one subscription for the reconcile pass, in the
	// same shape a delivery would have carried.
	FetchSubscription(ctx context.Context, providerSubID string) (SubscriptionEvent, error)
	// FetchCheckoutOutcome re-reads one checkout the dashboard started, in that same
	// shape. A zero SubscriptionEvent means "not settled yet" and is not an error; a
	// checkout the provider gave up on must return ErrCheckoutFailed instead.
	FetchCheckoutOutcome(ctx context.Context, sessionID string) (SubscriptionEvent, error)
}

// WebhookVerifier is the part of a provider the webhook route holds: a name to
// mount at and a signature to check, and nothing that moves money.
type WebhookVerifier interface {
	// Name is the provider's slug, stored on every row it produces and the path
	// segment its webhook mounts at; changing it orphans stored rows.
	Name() string

	// Verify authenticates a raw delivery, taking the exact bytes because every
	// signature scheme signs those, not a decoded message.
	Verify(headers http.Header, rawBody []byte) (Delivery, error)

	// CanVerify reports whether a signing secret is configured, i.e. whether Verify
	// can authenticate anything. False mounts no webhook route at all rather than
	// taking unverified deliveries on the money path.
	CanVerify() bool
}

// Delivery is one verified webhook, still in the provider's own vocabulary.
type Delivery struct {
	// WebhookID is the provider's id for this delivery. Its retry reuses it, which
	// is what makes the inbox's primary key a deduplication.
	WebhookID string
	EventType string
	// RawPayload is the body as sent. Verify reads these exact bytes; what the
	// inbox stores is jsonb, so it comes back canonicalized rather than verbatim.
	RawPayload []byte
	// DeliveredAt bounds payload freshness and is the CAS guard. From the signed
	// envelope, the one stamp uniform across event types.
	DeliveredAt time.Time
}

// SubscriptionEvent is a delivery in pug's vocabulary. The zero value means
// there is nothing to apply.
type SubscriptionEvent struct {
	ProviderSubID      string
	ProviderCustomerID string
	// ProductID is the provider's product. It is what resolves a plan slug: from
	// config for a catalog plan, from the org's row for a negotiated deal.
	ProductID string
	// OrgID is metadata.org_id, which a buyer can set on a static payment link. It
	// attributes only beside a ProductID an operator staged, and cross-checks a confirm.
	OrgID string
	// CheckoutRef is the token pug minted and stored before opening the checkout --
	// the one signal a buyer cannot forge, so it wins.
	CheckoutRef string

	Status SubStatus
	// ProviderStatus is the provider's own word, kept verbatim for when pug's
	// mapping is the thing in question.
	ProviderStatus string

	PriceCents int64
	Currency   string

	CurrentPeriodStart time.Time
	CurrentPeriodEnd   time.Time

	// GracePeriodEndsAt is read only when GracePeriodEndsAtKnown: it is then when the
	// provider's grace window for a failed card ends, zero for no window. Known is
	// false when the source cannot see the deadline (a read API that does not return
	// it), and the write then decides whether to keep the stored one.
	GracePeriodEndsAt      time.Time
	GracePeriodEndsAtKnown bool
	// GracePeriodEndsAtIssue says why the adapter set aside a deadline the delivery
	// carried, or should have carried, for the apply to log. Empty when nothing was in
	// doubt.
	GracePeriodEndsAtIssue string
}

// IsZero reports the "nothing to apply" disposition.
func (e SubscriptionEvent) IsZero() bool { return e.ProviderSubID == "" }

type CheckoutInput struct {
	ProductID string
	OrgID     string
	// CheckoutRef is the token pug stored against OrgID before calling the provider.
	// It rides the metadata and comes back on every delivery.
	CheckoutRef string
	// ReturnURL is where the provider sends the buyer after checkout. It is the
	// dashboard's billing page, not a provider page.
	ReturnURL string
	// CustomerEmail pre-fills the provider's form. Never the identity: a person can
	// admin two orgs, and a shared customer would misattribute a delivery.
	CustomerEmail string
	// CustomerName pre-fills the same form and is often empty: a magic-link signup
	// stores no name. Only an OIDC claim supplies one.
	CustomerName string
	// Theme is the palette the checkout renders in, so an overlay opened from the
	// dashboard does not land light on a dark page.
	Theme CheckoutTheme
}

// CheckoutTheme is a resolved mode, never a stored preference: "system" is already
// light or dark by the time a client sends it. Auto leaves it to the provider.
type CheckoutTheme string

const (
	CheckoutThemeAuto  CheckoutTheme = ""
	CheckoutThemeLight CheckoutTheme = "light"
	CheckoutThemeDark  CheckoutTheme = "dark"
)

// SubStatus is pug's subscription vocabulary. It is fixed and does not grow to
// fit a provider: a state pug has no word for is stored verbatim and refused by
// ParseSubStatus, which can only withhold a plan, never grant one.
type SubStatus string

const (
	SubStatusActive    SubStatus = "active"
	SubStatusPastDue   SubStatus = "past_due"
	SubStatusPaused    SubStatus = "paused"
	SubStatusCancelled SubStatus = "cancelled"
	SubStatusExpired   SubStatus = "expired"
	SubStatusFailed    SubStatus = "failed"
)

// Live reports whether the subscription supplies a plan. past_due is live on
// purpose: the card failed, the entitlement did not. The same set is hardcoded in
// six queries and in the one-live index, pinned by
// TestTheLiveStatusSetAgreesBetweenGoAndSQL, TestTheMetersLiveStatusSetAgreesWithGo,
// TestPastDueCountsAsBilled and TestPastDueHoldsTheOneLiveSlot.
func (s SubStatus) Live() bool {
	switch s {
	case SubStatusActive, SubStatusPastDue:
		return true
	case SubStatusPaused, SubStatusCancelled, SubStatusExpired, SubStatusFailed:
		return false
	}
	// A provider word pug has no name for.
	return false
}

// AllSubStatuses is pug's whole vocabulary, so a table-driven mapping can assert
// it covers them. The column itself is not constrained to these.
func AllSubStatuses() []SubStatus {
	return []SubStatus{
		SubStatusActive, SubStatusPastDue, SubStatusPaused,
		SubStatusCancelled, SubStatusExpired, SubStatusFailed,
	}
}

// ParseSubStatus narrows a stored word back to the vocabulary. An unrecognized
// value is not live, which is the safe direction; see SubStatus.
func ParseSubStatus(v string) (SubStatus, bool) {
	switch s := SubStatus(v); s {
	case SubStatusActive, SubStatusPastDue, SubStatusPaused,
		SubStatusCancelled, SubStatusExpired, SubStatusFailed:
		return s, true
	}
	return "", false
}

// Currency is the one pug sells in. subscription's shared apply refuses any other
// for all three writers (the webhook, reconcile and ConfirmCheckout), and the
// webhook and ConfirmCheckout check before it, so a foreign-currency delivery is
// consumed as rejected and a returning buyer is told why. Going multi-currency
// starts here, and renames price_cents with it.
const Currency = "USD"

// Payments is the provider wiring. Nil means no provider, which is legal.
type Payments struct {
	Provider PaymentProvider
	// Usage is the provider's metering half, nil when it has none.
	Usage UsageMeter
	// Charges reads payments back for the affiliate program, nil when the provider
	// cannot.
	Charges PaymentReader
	// ProductBySlug is the only product mapping. The webhook needs the inverse and
	// scans for it: a stored second map could disagree, and a slug that maps one way
	// takes money and then rejects the delivery.
	ProductBySlug map[string]string
	// ReturnURL is where the provider sends a buyer after checkout: the dashboard's
	// own billing page, never a provider page.
	ReturnURL string
}

// Configured reports whether a provider is wired. Safe on a nil *Payments, which
// is the no-provider shape.
func (p *Payments) Configured() bool { return p != nil && p.Provider != nil }

// ErrNoProvider is a money path refused because this deployment takes no money: no
// provider credentials, or billing switched off. Returned by subscription, never by an
// adapter.
var ErrNoProvider = errors.New("billing: no payments provider is configured")

// UsageStatement is one org's per-tier event counts for its current provider
// period, as the meter pass states them. TierEvents[k] is tier k+1's count.
type UsageStatement struct {
	CustomerID string
	EventID    string
	At         time.Time
	TierEvents []int64
}

// MinFixedFeeCents is the least fixed fee a usage product may carry: the provider
// refuses a payment under $1.00, so a product without it cannot collect a quiet
// month. A check, not a price: the fee lives on the product.
const MinFixedFeeCents = 100

// UsageMeter is the half of a provider that bills usage: pug states counts and the
// provider holds the rates. Kept apart from PaymentProvider so a provider that
// cannot meter, and every test fake of one, need not grow it.
type UsageMeter interface {
	// IngestUsage states a customer's per-tier counts for the current period. Each
	// tier's meter aggregates by max, so a repeated statement is inert and a lost
	// one is superseded by the next. Nil only once the provider holds the
	// statement: a request it accepted and then dropped is an error, or the meter
	// acknowledges a statement that never landed.
	IngestUsage(ctx context.Context, s UsageStatement) error
	// VerifyMetering checks the provider bills what IngestUsage states: a max meter
	// per tier, attached to every given product with no free threshold of its own
	// and no other meter beside them, on a fixed fee of at least MinFixedFeeCents.
	// Read-only. A finding wraps ErrMeteringMisconfigured and says what is wrong, for
	// an operator; any other error is a read that failed. Otherwise it returns each
	// product's price, in productIDs' order.
	VerifyMetering(ctx context.Context, tiers int, productIDs []string) ([]ProductPrice, error)
}

// ProductPrice is what a usage product charges a period before tax: FixedFeeCents,
// plus each tier's events at TierRates[k] cents apiece.
type ProductPrice struct {
	ProductID     string
	FixedFeeCents int64
	// TierRates[k] is tier k+1's rate as a plain decimal: rates run to fractions of a cent.
	TierRates []string
	// Unpriced is why pug leaves the product unpriced, with the price empty; empty when
	// it is priced. Unparseable marks a reason that is a rate pug could not parse: an
	// error for an operator, not a setting someone chose.
	Unpriced    string
	Unparseable bool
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

// PaymentReader reads a subscription's payments back from the provider. Apart from
// PaymentProvider for the same reason as UsageMeter.
type PaymentReader interface {
	// SucceededPaymentIDs lists one subscription's succeeded payments created at or
	// after since.
	SucceededPaymentIDs(ctx context.Context, providerSubID string, since time.Time) ([]string, error)
	FetchPayment(ctx context.Context, paymentID string) (Payment, error)
}
