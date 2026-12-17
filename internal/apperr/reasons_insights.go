package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Insights domain reasons.
var (
	ReasonInvalidInsightQuery = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY)
	ReasonFindingTooLarge     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_FINDING_TOO_LARGE)
)
