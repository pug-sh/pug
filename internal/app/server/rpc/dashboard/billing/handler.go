package billing

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/affiliates"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/billing/meter"
	"github.com/pug-sh/pug/internal/core/billing/subscription"
	billingv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/billing/v1"
)

// orgNames knows which orgs have names on their own domains, as *endpoints.Service does.
type orgNames interface {
	OrgHasNames(ctx context.Context, orgID string) (bool, error)
}

// Role gating is enforced by rpc.AuthzInterceptor before any handler runs. Not that
// the org still exists: it can be deleted between the two reads.
type Server struct {
	entitlements  *entitlement.Service
	subscriptions *subscription.Service
	meters        *meter.Reader
	names         orgNames
	// Nil is the affiliate program off.
	affiliates *affiliates.Service
}

// NewServer reads the entitlement service off subscriptions rather than taking one
// beside it. GetBillingStatus reports billing_enabled from one and purchasable from
// the other, so a pair wired apart would contradict itself in a single response.
func NewServer(subscriptions *subscription.Service, meters *meter.Reader, names orgNames, affiliateProgram *affiliates.Service) *Server {
	if subscriptions == nil {
		panic("billing: subscription service is nil")
	}
	if meters == nil {
		panic("billing: meter reader is nil")
	}
	if names == nil {
		panic("billing: names are nil")
	}
	return &Server{entitlements: subscriptions.Entitlements(), subscriptions: subscriptions, meters: meters, names: names, affiliates: affiliateProgram}
}

func (s *Server) GetBillingStatus(
	ctx context.Context,
	req *connect.Request[billingv1.GetBillingStatusRequest],
) (*connect.Response[billingv1.GetBillingStatusResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	orgID := req.Msg.GetOrgId()
	// The stored row, for purchasable and the deal's product, whose id never reaches
	// the wire. Read first, so a cancellation and a product swap between the two
	// reads cannot price the cancelled subscription's period at the new product.
	rec, err := s.entitlements.StoredRecord(ctx, orgID)
	if err != nil {
		if errors.Is(err, entitlement.ErrOrgNotFound) {
			return nil, apperr.NotFound(apperr.ReasonOrgNotFound, "org not found", apperr.Resource("org", orgID))
		}
		return nil, internalErr()
	}
	ent, err := s.entitlements.GetEntitlement(ctx, orgID, time.Now())
	if err != nil {
		if errors.Is(err, entitlement.ErrOrgNotFound) {
			return nil, apperr.NotFound(apperr.ReasonOrgNotFound, "org not found", apperr.Resource("org", orgID))
		}
		return nil, internalErr()
	}

	resp := billingv1.GetBillingStatusResponse_builder{
		BillingEnabled: proto.Bool(ent.BillingEnabled),
		Plan: billingv1.Plan_builder{
			Slug:        proto.String(ent.Slug),
			DisplayName: proto.String(ent.DisplayName),
		}.Build(),
		PeriodEnd:   timestamppb.New(ent.PeriodEnd),
		PeriodStart: timestamppb.New(ent.PeriodStart),
		Status:      statusToRPC(ent.Status).Enum(),
	}.Build()
	// The free allowance. Absent means NONE, which a disabled deployment and an
	// unresolvable plan both report. A zero would tell every org on a self-hosted
	// install it is over.
	resp.SetIncludedEvents(int64Value(ent.IncludedEvents))
	// Absent means no bound, never zero: nothing prunes on this number, so a 0
	// would promise a deletion that has not happened and cannot.
	resp.SetRetentionDays(int64Value(ent.RetentionDays))
	resp.SetSubscriptionStatus(subStatusToRPC(ent.SubStatus))
	// Read from the same helpers the two session RPCs refuse on, so a button the
	// dashboard renders and a call that would fail cannot drift apart.
	resp.SetPurchasable(s.subscriptions.Purchasable(rec))
	resp.SetManageable(s.subscriptions.Manageable(ctx, orgID))
	resp.SetCurrentPeriodStart(timestamp(ent.SubPeriodStart))
	resp.SetCurrentPeriodEnd(timestamp(ent.SubPeriodEnd))
	resp.SetGracePeriodEndsAt(timestamp(ent.SubGracePeriodEndsAt))
	resp.SetContractEndsAt(timestamp(ent.ContractEndsAt))
	// Looked for only where the entitlement doesn't answer it: the dashboard makes this
	// call on every page.
	withoutPlan := false
	if !ent.DomainNames {
		if withoutPlan, err = s.names.OrgHasNames(ctx, orgID); err != nil {
			return nil, internalErr()
		}
	}
	resp.SetNamesWithoutPlan(withoutPlan)
	// Each tier's count as last stated to the provider, priced where the rates are known.
	if ent.SubStatus.Live() && !ent.SubPeriodStart.IsZero() {
		stated, ok, err := s.meters.Stated(ctx, orgID, ent.SubPeriodStart)
		if err != nil {
			return nil, internalErr()
		}
		if tiers, known := tierUsage(stated); ok && known {
			resp.SetTierUsage(tiers)
			resp.SetTierUsageAsOf(timestamppb.New(stated.AsOf))
			if err := s.setBill(ctx, resp, rec, ent, stated); err != nil {
				return nil, internalErr()
			}
		}
	}
	return connect.NewResponse(resp), nil
}

// setBill prices the stated tiers at the subscription's product. A period split by
// another plan than the org's current one (a deal's base plan) is left unpriced:
// its tiers are not the ones the product's rates are for.
func (s *Server) setBill(ctx context.Context, resp *billingv1.GetBillingStatusResponse, rec entitlement.Record,
	ent entitlement.Entitlement, stated meter.Stated,
) error {
	product, ok := s.subscriptions.Product(rec, ent.Slug)
	if !ok || stated.PlanSlug != ent.TierPlanSlug {
		return nil
	}
	bill, ok, err := s.meters.Bill(ctx, product, stated)
	if err != nil || !ok {
		return err
	}
	for k, tier := range resp.GetTierUsage() {
		tier.SetAmountCents(wrapperspb.Int64(bill.TierCents[k]))
	}
	resp.SetFixedFeeCents(wrapperspb.Int64(bill.FixedFeeCents))
	resp.SetCurrentPeriodAmountCents(wrapperspb.Int64(bill.TotalCents))
	return nil
}

// tierUsage pairs each stated count with its tier's bounds, under the plan and the
// allowance the period was split by: the bounds meter.Split used. False for a plan
// the catalog no longer knows: bounds taken from any other would misdescribe what
// the provider bills.
func tierUsage(stated meter.Stated) ([]*billingv1.TierUsage, bool) {
	bounds, ok := entitlement.TiersFor(stated.PlanSlug)
	if !ok || len(bounds)+1 != len(stated.Tiers) {
		return nil, false
	}
	out := make([]*billingv1.TierUsage, len(stated.Tiers))
	var prev int64
	for k, n := range stated.Tiers {
		tier := billingv1.TierUsage_builder{FromEvents: proto.Int64(max(prev, stated.Allowance)), Events: proto.Int64(n)}.Build()
		// The last tier is unbounded, so its bound stays absent rather than 0.
		if k < len(bounds) {
			tier.SetUpToEvents(wrapperspb.Int64(bounds[k]))
			prev = bounds[k]
		}
		out[k] = tier
	}
	return out, true
}

// The service logs and records at source, so the handler only translates.
func internalErr() error {
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// int64Value keeps an absent number absent on the wire: protoc-gen-es renders an
// edition-2023 singular scalar as a non-optional bigint, so "no allowance" would
// land in the dashboard as an allowance of zero.
func int64Value(v *int64) *wrapperspb.Int64Value {
	if v == nil {
		return nil
	}
	return wrapperspb.Int64(*v)
}

// timestamp keeps an absent instant absent on the wire: a zero time sent as a
// timestamp would reach the dashboard as 0001-01-01, a date to render.
func timestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// An unset theme is the client declining to say, not a light one: the checkout
// then opens in the provider's own configured default rather than a mode pug guessed.
func checkoutTheme(t billingv1.CheckoutTheme) corebilling.CheckoutTheme {
	switch t {
	case billingv1.CheckoutTheme_CHECKOUT_THEME_LIGHT:
		return corebilling.CheckoutThemeLight
	case billingv1.CheckoutTheme_CHECKOUT_THEME_DARK:
		return corebilling.CheckoutThemeDark
	default:
		return corebilling.CheckoutThemeAuto
	}
}

// CreateCheckoutSession opens a provider checkout and returns the URL. The request
// names a plan slug; the amount lives on the provider's product.
func (s *Server) CreateCheckoutSession(
	ctx context.Context,
	req *connect.Request[billingv1.CreateCheckoutSessionRequest],
) (*connect.Response[billingv1.CreateCheckoutSessionResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	orgID := req.Msg.GetOrgId()
	// The buyer's own address and name, so the provider's form is pre-filled. Never
	// the identity: a customer is created per checkout, or attribution lands wrong.
	principal, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}

	sessionID, url, err := s.subscriptions.CreateCheckoutSession(ctx, subscription.Checkout{
		OrgID:    orgID,
		PlanSlug: req.Msg.GetPlanSlug(),
		Email:    principal.Customer.Email,
		Name:     principal.Customer.DisplayName,
		Theme:    checkoutTheme(req.Msg.GetTheme()),
	})
	if err != nil {
		return nil, checkoutErr(err, orgID, req.Msg.GetPlanSlug())
	}
	// Only once the checkout opened, so a refused one stores no referral. The buyer
	// has not paid yet, so this checkout has made no subscription row.
	s.affiliates.AttributeAtCheckout(ctx, orgID, principal.Customer.ID, req.Msg.GetAffiliateReferral())
	return connect.NewResponse(billingv1.CreateCheckoutSessionResponse_builder{
		CheckoutUrl: proto.String(url),
		SessionId:   proto.String(sessionID),
	}.Build()), nil
}

// ConfirmCheckout verifies a returning buyer's checkout against the provider.
func (s *Server) ConfirmCheckout(
	ctx context.Context,
	req *connect.Request[billingv1.ConfirmCheckoutRequest],
) (*connect.Response[billingv1.ConfirmCheckoutResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	orgID := req.Msg.GetOrgId()
	confirmed, err := s.subscriptions.ConfirmCheckout(ctx, orgID, req.Msg.GetSessionId(), time.Now())
	if err != nil {
		return nil, confirmErr(err, orgID)
	}
	return connect.NewResponse(billingv1.ConfirmCheckoutResponse_builder{
		Confirmed: proto.Bool(confirmed),
	}.Build()), nil
}

// confirmErr translates the confirm path: every case below has already taken the
// customer's money, so none may fall through to checkoutErr, which answers as
// though none had moved. FailedPrecondition throughout: a person is needed.
func confirmErr(err error, orgID string) error {
	paid := func(reason apperr.Reason, msg string) error {
		return apperr.FailedPrecondition(reason, msg,
			apperr.Precondition(string(reason), orgID,
				"the payment succeeded; it cannot be applied automatically"))
	}
	switch {
	case errors.Is(err, subscription.ErrCheckoutNotForOrg):
		return apperr.PermissionDenied(apperr.ReasonBillingCheckoutNotForOrg,
			"this checkout does not belong to this organization")
	case errors.Is(err, subscription.ErrCurrencyNotSupported):
		return paid(apperr.ReasonBillingCurrencyUnsupported,
			"this subscription is billed in a currency pug does not support")
	case errors.Is(err, subscription.ErrNotPurchasable):
		return paid(apperr.ReasonBillingProductUnmapped,
			"this subscription is for a product pug cannot match to a plan")
	case errors.Is(err, subscription.ErrTwoLiveSubscriptions):
		return paid(apperr.ReasonBillingTwoLiveSubscriptions,
			"this organization already has a live subscription")
	case errors.Is(err, subscription.ErrSubscriptionUnapplicable):
		return paid(apperr.ReasonBillingSubscriptionUnapplicable,
			"this subscription is in a state pug cannot record")
	case errors.Is(err, corebilling.ErrCheckoutFailed):
		// The one case where no money moved, so it says so plainly rather than
		// sending the buyer to support.
		return apperr.FailedPrecondition(apperr.ReasonBillingCheckoutFailed,
			"this checkout did not complete, and nothing has been charged",
			apperr.Precondition(string(apperr.ReasonBillingCheckoutFailed), orgID,
				"the payment did not go through"))
	}
	return checkoutErr(err, orgID, "")
}

// CreatePortalSession opens the provider's customer portal, which is where plan
// changes, card updates, invoices and cancellation live.
func (s *Server) CreatePortalSession(
	ctx context.Context,
	req *connect.Request[billingv1.CreatePortalSessionRequest],
) (*connect.Response[billingv1.CreatePortalSessionResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	orgID := req.Msg.GetOrgId()
	url, err := s.subscriptions.CreatePortalSession(ctx, orgID)
	if err != nil {
		return nil, checkoutErr(err, orgID, "")
	}
	return connect.NewResponse(billingv1.CreatePortalSessionResponse_builder{
		PortalUrl: proto.String(url),
	}.Build()), nil
}

// ListPlans returns what this deployment sells the org: the plans on sale, and its
// own deal. Never a product id: the dashboard renders a buy button from
// `purchasable` alone.
func (s *Server) ListPlans(
	ctx context.Context,
	req *connect.Request[billingv1.ListPlansRequest],
) (*connect.Response[billingv1.ListPlansResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	orgID := req.Msg.GetOrgId()
	options, err := s.subscriptions.PlanOptions(ctx, orgID)
	if err != nil {
		if errors.Is(err, entitlement.ErrOrgNotFound) {
			return nil, apperr.NotFound(apperr.ReasonOrgNotFound, "org not found", apperr.Resource("org", orgID))
		}
		return nil, internalErr()
	}

	plans := make([]*billingv1.PlanOption, 0, len(options))
	for _, opt := range options {
		plans = append(plans, billingv1.PlanOption_builder{
			DisplayName:    proto.String(opt.DisplayName),
			IncludedEvents: int64Value(opt.IncludedEvents),
			Purchasable:    proto.Bool(opt.Purchasable),
			RetentionDays:  int64Value(opt.RetentionDays),
			Slug:           proto.String(opt.Slug),
		}.Build())
	}
	return connect.NewResponse(billingv1.ListPlansResponse_builder{Plans: plans}.Build()), nil
}

// checkoutErr translates the session paths. A provider call that simply failed is
// internal: its message is the provider's and must not reach an API consumer.
func checkoutErr(err error, orgID, planSlug string) error {
	switch {
	case errors.Is(err, entitlement.ErrOrgNotFound):
		return apperr.NotFound(apperr.ReasonOrgNotFound, "org not found", apperr.Resource("org", orgID))
	case errors.Is(err, corebilling.ErrNoProvider):
		return apperr.Unavailable(apperr.ReasonBillingUnavailable,
			"this deployment has no payments provider configured")
	case errors.Is(err, entitlement.ErrPlanNotFound):
		return apperr.NotFound(apperr.ReasonBillingPlanNotFound, "no such plan",
			apperr.Resource("plan", planSlug))
	case errors.Is(err, subscription.ErrNotPurchasable):
		return apperr.FailedPrecondition(apperr.ReasonBillingNotPurchasable,
			"this plan cannot be purchased",
			apperr.Precondition(string(apperr.ReasonBillingNotPurchasable), planSlug,
				"no product is configured for this plan"))
	case errors.Is(err, subscription.ErrNoCustomer):
		return apperr.FailedPrecondition(apperr.ReasonBillingNoCustomer,
			"this organization has no billing account yet",
			apperr.Precondition(string(apperr.ReasonBillingNoCustomer), orgID,
				"the organization has never completed a checkout"))
	}
	return internalErr()
}

func statusToRPC(s entitlement.Status) billingv1.BillingStatus {
	switch s {
	case entitlement.StatusActive:
		return billingv1.BillingStatus_BILLING_STATUS_ACTIVE
	case entitlement.StatusFree:
		return billingv1.BillingStatus_BILLING_STATUS_FREE
	}
	return billingv1.BillingStatus_BILLING_STATUS_UNSPECIFIED
}

// subStatusToRPC maps pug's subscription vocabulary. A stored word outside it
// reports UNSPECIFIED, which is what resolution does with it too: not live.
func subStatusToRPC(s corebilling.SubStatus) billingv1.SubscriptionStatus {
	switch s {
	case corebilling.SubStatusActive:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_ACTIVE
	case corebilling.SubStatusPastDue:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_PAST_DUE
	case corebilling.SubStatusPaused:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_PAUSED
	case corebilling.SubStatusCancelled:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_CANCELLED
	case corebilling.SubStatusExpired:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_EXPIRED
	case corebilling.SubStatusFailed:
		return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_FAILED
	}
	return billingv1.SubscriptionStatus_SUBSCRIPTION_STATUS_UNSPECIFIED
}
