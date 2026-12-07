package apperr

// SDK recordings (session replay) domain reasons.
var (
	// The session can't record: recording is off for the project, the org may not
	// record, or a cap or limit is reached. Deliberately one reason for all of them,
	// so a public-key holder learns nothing about which.
	ReasonRecordingUnavailable = codes.add("RECORDING_UNAVAILABLE")
	// The upload came from a known crawler.
	ReasonRecordingRefused = codes.add("RECORDING_REFUSED")
	// The project's uploads for the day passed its byte budget.
	ReasonRecordingBudgetExhausted = codes.add("RECORDING_BUDGET_EXHAUSTED")
)
