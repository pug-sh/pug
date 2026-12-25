package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Session replay (recordings) domain reasons: the SDK's uploads.
var (
	ReasonRecordingUnavailable     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_RECORDING_UNAVAILABLE)
	ReasonRecordingRefused         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_RECORDING_REFUSED)
	ReasonRecordingBudgetExhausted = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_RECORDING_BUDGET_EXHAUSTED)
)
