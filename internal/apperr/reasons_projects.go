package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Projects domain reasons.
var (
	ReasonProjectNotFound = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PROJECT_NOT_FOUND)
	ReasonInvalidTimezone = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_TIMEZONE)
	ReasonApiKeyNotFound  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_API_KEY_NOT_FOUND)
)
