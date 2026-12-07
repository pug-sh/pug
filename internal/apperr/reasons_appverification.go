package apperr

// App verification reasons.
var (
	ReasonAppClaimInvalidInput = codes.add("APP_CLAIM_INVALID_INPUT")
	ReasonAppClaimNotFound     = codes.add("APP_CLAIM_NOT_FOUND")
	ReasonAppClaimConflict     = codes.add("APP_CLAIM_CONFLICT")
	ReasonAppClaimInvalidState = codes.add("APP_CLAIM_INVALID_STATE")
)
