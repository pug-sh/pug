package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Activity domain reasons.
var (
	ReasonInvalidActivityFilter = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_ACTIVITY_FILTER)
)
