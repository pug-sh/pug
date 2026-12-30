package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Dashboards domain reasons.
var (
	ReasonDashboardNotFound         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_NOT_FOUND)
	ReasonDashboardTileNotFound     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_TILE_NOT_FOUND)
	ReasonInvalidTileContent        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_TILE_CONTENT)
	ReasonDashboardTileNameConflict = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_TILE_NAME_CONFLICT)
	ReasonDashboardChanged          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_CHANGED)
	ReasonDashboardShared           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_SHARED)
	ReasonInvalidTilePosition       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_TILE_POSITION)
	ReasonDashboardTileLimit        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DASHBOARD_TILE_LIMIT)
	ReasonSharePasswordRequired     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SHARE_PASSWORD_REQUIRED)
	ReasonSharePasswordWrong        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SHARE_PASSWORD_WRONG)
	ReasonShareUnlockLimit          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SHARE_UNLOCK_LIMIT)
)
