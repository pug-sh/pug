package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Audiences domain reasons.
var (
	ReasonInvalidAudience  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_AUDIENCE)
	ReasonAudienceNotFound = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_AUDIENCE_NOT_FOUND)
	ReasonAudienceChanged  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_AUDIENCE_CHANGED)
)
