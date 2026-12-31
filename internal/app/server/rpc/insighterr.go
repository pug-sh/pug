package rpc

import (
	"errors"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/savedevents"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
)

// InsightErr is the answer for an insight query that failed. One that was wrong or hit a limit says
// what to do about it, and any other failure says nothing of itself.
func InsightErr(err error) error {
	if invalid, ok := errors.AsType[*coreinsights.InvalidQueryError](err); ok {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, "invalid query parameters: "+invalid.Message)
	}
	if limit, ok := errors.AsType[*coreinsights.LimitError](err); ok {
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonOf(limit.Reason), limit.Message)
	}
	if missing, ok := errors.AsType[*savedevents.MissingError](err); ok {
		if missing.Reason == commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED {
			return apperr.FailedPrecondition(apperr.ReasonSavedEventDeleted, missing.Message)
		}
		return apperr.NotFound(apperr.ReasonSavedEventNotFound, missing.Message)
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}
