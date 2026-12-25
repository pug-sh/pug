package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Alert email domain reasons.
var (
	ReasonAlertKindNotSent = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ALERT_KIND_NOT_SENT)
	ReasonEmailNotVerified = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_NOT_VERIFIED)
)
