package apperr

var (
	ReasonInvalidAudience  = codes.add("INVALID_AUDIENCE")
	ReasonAudienceNotFound = codes.add("AUDIENCE_NOT_FOUND")
	ReasonAudienceChanged  = codes.add("AUDIENCE_CHANGED")
)
