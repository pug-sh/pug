package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Endpoints domain reasons.
var (
	ReasonEndpointNotFound       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ENDPOINT_NOT_FOUND)
	ReasonEndpointLimitReached   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ENDPOINT_LIMIT_REACHED)
	ReasonEndpointTaken          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ENDPOINT_TAKEN)
	ReasonEndpointAddressInvalid = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ENDPOINT_ADDRESS_INVALID)
	ReasonEndpointNameNeedsPlan  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ENDPOINT_NAME_NEEDS_PLAN)
)
