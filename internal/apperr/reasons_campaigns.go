package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Campaigns domain reasons.
var (
	ReasonInvalidNotificationData = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_NOTIFICATION_DATA)
	ReasonCampaignNotFound        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CAMPAIGN_NOT_FOUND)
	ReasonCampaignBeingSent       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CAMPAIGN_BEING_SENT)
)
