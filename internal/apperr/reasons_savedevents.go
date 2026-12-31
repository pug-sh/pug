package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Saved events domain reasons.
var (
	ReasonSavedEventNotFound     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_NOT_FOUND)
	ReasonSavedEventChanged      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_CHANGED)
	ReasonSavedEventLimitReached = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_LIMIT_REACHED)
	ReasonSavedEventNameTaken    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_NAME_TAKEN)
	ReasonSavedEventInvalid      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_INVALID)
	ReasonSavedEventDeleted      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED)
)
