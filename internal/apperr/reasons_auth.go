package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// Auth domain reasons. Credential/token flows use deliberately ambiguous reasons
// to avoid account-enumeration; see the design spec.
var (
	ReasonInvalidCredentials          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_CREDENTIALS)
	ReasonInvalidToken                = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_TOKEN)
	ReasonPasswordTooLong             = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PASSWORD_TOO_LONG)
	ReasonOAuthProviderDisabled       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_OAUTH_PROVIDER_DISABLED)
	ReasonOAuthCredentialInvalid      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_OAUTH_CREDENTIAL_INVALID)
	ReasonOAuthProviderUnavailable    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_OAUTH_PROVIDER_UNAVAILABLE)
	ReasonSSORequired                 = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_REQUIRED)
	ReasonSSOConnectionDomainMismatch = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_SSO_CONNECTION_DOMAIN_MISMATCH)
	ReasonTurnstileFailed             = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_TURNSTILE_FAILED)
	ReasonTurnstileUnavailable        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_TURNSTILE_UNAVAILABLE)
	ReasonPersonRequired              = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PERSON_REQUIRED)
)
