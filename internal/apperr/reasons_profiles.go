package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Profiles domain reasons.
var (
	ReasonProfileNotFound         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PROFILE_NOT_FOUND)
	ReasonInvalidPageToken        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_PAGE_TOKEN)
	ReasonInvalidProfileFilter    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_PROFILE_FILTER)
	ReasonInvalidProfileSort      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_PROFILE_SORT)
	ReasonDeletionRequestNotFound = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DELETION_REQUEST_NOT_FOUND)
	ReasonIdentifyTooLarge        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_IDENTIFY_TOO_LARGE)
)
