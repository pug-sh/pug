package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// MCP grants domain reasons.
var (
	ReasonMCPOAuthDisabled        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_OAUTH_DISABLED)
	ReasonMCPClientInvalid        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_CLIENT_INVALID)
	ReasonMCPClientUnavailable    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_CLIENT_UNAVAILABLE)
	ReasonMCPRedirectNotListed    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_REDIRECT_NOT_LISTED)
	ReasonMCPAuthorizationInvalid = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_AUTHORIZATION_INVALID)
	ReasonMCPGrantNotFound        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_GRANT_NOT_FOUND)
	ReasonMCPNoOrg                = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_NO_ORG)
	ReasonMCPApprovalOutdated     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_MCP_APPROVAL_OUTDATED)
)
