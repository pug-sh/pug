package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Annotations domain reasons.
var (
	ReasonAnnotationNotFound          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_NOT_FOUND)
	ReasonAnnotationNotEditable       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_NOT_EDITABLE)
	ReasonAnnotationEmojiUnsupported  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_EMOJI_UNSUPPORTED)
	ReasonAnnotationRangeInvalid      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_RANGE_INVALID)
	ReasonAnnotationChanged           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_CHANGED)
	ReasonAnnotationChartQueryInvalid = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ANNOTATION_CHART_QUERY_INVALID)
)
