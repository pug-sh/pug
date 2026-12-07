package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// SDK events domain reasons.
var (
	ReasonCookielessIdentityUnavailable = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_COOKIELESS_IDENTITY_UNAVAILABLE)
)
