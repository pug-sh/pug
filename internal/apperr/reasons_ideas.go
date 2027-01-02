package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Ideas domain reasons.
var (
	ReasonIdeaNotFound     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_IDEA_NOT_FOUND)
	ReasonIdeaLimitReached = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_IDEA_LIMIT_REACHED)
	ReasonIdeaEventInvalid = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_IDEA_EVENT_INVALID)
	ReasonIdeaTryRunning   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_IDEA_TRY_RUNNING)
)
