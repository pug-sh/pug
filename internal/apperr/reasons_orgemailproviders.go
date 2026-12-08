package apperr

import commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"

// OrgEmailProviders domain reasons.
var (
	ReasonEmailProviderNotFound          = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_PROVIDER_NOT_FOUND)
	ReasonEmailProviderEncryptionMissing = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_PROVIDER_ENCRYPTION_KEY_MISSING)
	ReasonEmailProviderDecryptFailed     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_PROVIDER_SECRET_DECRYPT_FAILED)
	ReasonInvalidEmailProviderConfig     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_EMAIL_PROVIDER_CONFIG)
	ReasonEmailTestSendUnavailable       = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_TEST_SEND_UNAVAILABLE)
	ReasonEmailTestRecipientMismatch     = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_EMAIL_TEST_RECIPIENT_MISMATCH)
)
