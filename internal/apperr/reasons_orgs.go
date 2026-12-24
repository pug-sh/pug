package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Orgs domain reasons.
var (
	ReasonOrgNotFound              = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_NOT_FOUND)
	ReasonOrgNotAMember            = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_NOT_A_MEMBER)
	ReasonOrgAdminRequired         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_ADMIN_REQUIRED)
	ReasonOrgRoleForbidden         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_ROLE_FORBIDDEN)
	ReasonOrgMemberNotFound        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_MEMBER_NOT_FOUND)
	ReasonOrgMemberAlreadyExists   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_MEMBER_ALREADY_EXISTS)
	ReasonOrgCannotRemoveSelf      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_CANNOT_REMOVE_SELF)
	ReasonOrgUnsupportedRole       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_UNSUPPORTED_ROLE)
	ReasonCannotRemoveLastAdmin    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CANNOT_REMOVE_LAST_ADMIN)
	ReasonCannotDemoteLastAdmin    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CANNOT_DEMOTE_LAST_ADMIN)
	ReasonCannotLeaveAsLastMember  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CANNOT_LEAVE_AS_LAST_MEMBER)
	ReasonInvitationNotFound       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVITATION_NOT_FOUND)
	ReasonInvitationNotPending     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVITATION_NOT_PENDING)
	ReasonInvitationAlreadyPending = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVITATION_ALREADY_PENDING)
	ReasonInvitationWrongEmail     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVITATION_WRONG_EMAIL)
	ReasonInvitationSendLimit      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVITATION_SEND_LIMIT)
	ReasonProjectNameTaken         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PROJECT_NAME_TAKEN)

	ReasonOrgCreationRestricted    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ORG_CREATION_RESTRICTED)
	ReasonDomainInvalid            = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_INVALID)
	ReasonDomainNotFound           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_NOT_FOUND)
	ReasonDomainLimitReached       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_LIMIT_REACHED)
	ReasonDomainNotVerified        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_NOT_VERIFIED)
	ReasonDomainVerificationFailed = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_VERIFICATION_FAILED)
	ReasonDomainLookupFailed       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_LOOKUP_FAILED)
	ReasonDomainSSONotSeen         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_SSO_NOT_SEEN)

	ReasonSSOConnectionsDisabled       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTIONS_DISABLED)
	ReasonSSOConnectionNotFound        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_NOT_FOUND)
	ReasonSSOConnectionLimitReached    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_LIMIT_REACHED)
	ReasonSSOConnectionIssuerInvalid   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_ISSUER_INVALID)
	ReasonSSOConnectionDiscoveryFailed = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_DISCOVERY_FAILED)
	ReasonSSOConnectionSecretRequired  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_SECRET_REQUIRED)
	ReasonSSOConnectionInUse           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_IN_USE)
	ReasonSSOConnectionGoogleIssuer    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_GOOGLE_ISSUER)
	ReasonDomainSSOConnectionTaken     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DOMAIN_SSO_CONNECTION_TAKEN)
)
