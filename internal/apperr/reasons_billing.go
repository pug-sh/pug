package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Billing domain reasons.
var (
	ReasonBillingUnavailable    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_UNAVAILABLE)
	ReasonBillingNotPurchasable = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_NOT_PURCHASABLE)
	ReasonBillingNoCustomer     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_NO_CUSTOMER)
	ReasonBillingPlanNotFound   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_PLAN_NOT_FOUND)

	// Confirmation reasons; confirmErr owns which of these answer a checkout whose
	// money is already in. PRODUCT_UNMAPPED and NOT_PURCHASABLE above translate the
	// same sentinel — one after money moved, one before.
	ReasonBillingCheckoutNotForOrg        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_CHECKOUT_NOT_FOR_ORG)
	ReasonBillingCurrencyUnsupported      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_CURRENCY_UNSUPPORTED)
	ReasonBillingProductUnmapped          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_PRODUCT_UNMAPPED)
	ReasonBillingTwoLiveSubscriptions     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_TWO_LIVE_SUBSCRIPTIONS)
	ReasonBillingCheckoutFailed           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_CHECKOUT_FAILED)
	ReasonBillingSubscriptionUnapplicable = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_BILLING_SUBSCRIPTION_UNAPPLICABLE)
)
