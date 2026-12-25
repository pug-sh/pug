package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Goals domain reasons.
var (
	ReasonGoalNotFound     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_GOAL_NOT_FOUND)
	ReasonGoalChanged      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_GOAL_CHANGED)
	ReasonGoalLimitReached = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_GOAL_LIMIT_REACHED)
	ReasonGoalNameTaken    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_GOAL_NAME_TAKEN)
	ReasonGoalEventInvalid = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_GOAL_EVENT_INVALID)
)
