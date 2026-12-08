package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// App verification domain reasons.
var (
	ReasonAppClaimInvalidInput = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_APP_CLAIM_INVALID_INPUT)
	ReasonAppClaimNotFound     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_APP_CLAIM_NOT_FOUND)
	ReasonAppClaimConflict     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_APP_CLAIM_CONFLICT)
	ReasonAppClaimInvalidState = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_APP_CLAIM_INVALID_STATE)
)
