package rpc

import (
	"errors"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
)

// InsightErr is the answer for an insight query that failed. One that was wrong or hit a limit says
// what to do about it, and any other failure says nothing of itself.
func InsightErr(err error) error {
	if invalid, ok := errors.AsType[*coreinsights.InvalidQueryError](err); ok {
		return apperr.Invalid(apperr.ReasonInvalidInsightQuery, "invalid query parameters: "+invalid.Message)
	}
	if limit, ok := errors.AsType[*coreinsights.LimitError](err); ok {
		return apperr.Err(connect.CodeResourceExhausted, apperr.ReasonResourceExhausted, limit.Message)
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}
