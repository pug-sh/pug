package apperr

// Profiles domain reasons.
var (
	ReasonProfileNotFound         = codes.add("PROFILE_NOT_FOUND")
	ReasonInvalidPageToken        = codes.add("INVALID_PAGE_TOKEN")
	ReasonInvalidProfileFilter    = codes.add("INVALID_PROFILE_FILTER")
	ReasonInvalidProfileSort      = codes.add("INVALID_PROFILE_SORT")
	ReasonDeletionRequestNotFound = codes.add("DELETION_REQUEST_NOT_FOUND")
	ReasonIdentifyTooLarge        = codes.add("IDENTIFY_TOO_LARGE")
)
