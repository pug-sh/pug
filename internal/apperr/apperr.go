// Package apperr defines application errors tagged with a stable reason code.
// The correlation id is attached centrally by the RPC error interceptor; this
// package carries the {code, reason, message} triple plus optional typed
// google.rpc detail payloads. Reason names come from common.errors.v1.ErrorReason.
package apperr

import (
	"fmt"
	"strings"

	"connectrpc.com/connect"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Domain namespaces all reason codes (google.rpc.ErrorInfo style).
const Domain = "pug.sh"

// Reason is the stable string sent in google.rpc.ErrorInfo. It is the protobuf
// enum name with the ERROR_REASON_ prefix removed.
type Reason string

const reasonPrefix = "ERROR_REASON_"

var catalogReasons = commonerrorsv1.ErrorReason_ERROR_REASON_UNSPECIFIED.Descriptor().Values()

func reasonFromCatalog(value commonerrorsv1.ErrorReason) Reason {
	name, ok := strings.CutPrefix(value.String(), reasonPrefix)
	if !ok || value == commonerrorsv1.ErrorReason_ERROR_REASON_UNSPECIFIED {
		panic(fmt.Sprintf("apperr: invalid catalog reason %v", value))
	}
	return Reason(name)
}

// ReasonOf returns the Reason of a catalog value. Core packages carry the value
// rather than import this one, which brings in Connect.
func ReasonOf(value commonerrorsv1.ErrorReason) Reason { return reasonFromCatalog(value) }

// Error is an application error tagged with a stable, public reason code. It is
// immutable once built by Err: the fields are unexported and read through
// accessors, so neither a consumer holding the recovered *Error nor an Option
// can rewrite the code/reason/message after construction.
type Error struct {
	code    connect.Code
	reason  Reason
	message string
	details []proto.Message
}

func (e *Error) Error() string { return e.message }

// Code returns the Connect code the error maps to.
func (e *Error) Code() connect.Code { return e.code }

// Reason returns the stable, registered reason code.
func (e *Error) Reason() Reason { return e.reason }

// Message returns the client-facing message.
func (e *Error) Message() string { return e.message }

// Details returns the detail payloads to attach to the response.
func (e *Error) Details() []proto.Message { return e.details }

// detailSink is the only mutation surface exposed to Options. It can accumulate
// detail payloads but cannot touch the Error's code/reason/message,
// which keeps those invariant-bearing fields construct-only.
type detailSink struct{ details []proto.Message }

// Option augments an Error with typed error details.
type Option func(*detailSink)

// Err builds a tagged application error. Pass a catalog reason. An unknown or
// unspecified reason panics.
func Err(code connect.Code, reason Reason, message string, opts ...Option) error {
	value := catalogReasons.ByName(protoreflect.Name(reasonPrefix + string(reason)))
	if value == nil || value.Number() == 0 {
		panic(fmt.Sprintf("apperr: unknown reason %q (see proto/common/errors/v1/errors.proto)", reason))
	}
	var sink detailSink
	for _, opt := range opts {
		opt(&sink)
	}
	return &Error{code: code, reason: reason, message: message, details: sink.details}
}

// Generic reasons — mirror Connect codes, used as fallbacks for untagged errors.
var (
	ReasonUnknown            = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_UNKNOWN)
	ReasonCanceled           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_CANCELED)
	ReasonInvalidArgument    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_ARGUMENT)
	ReasonDeadlineExceeded   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DEADLINE_EXCEEDED)
	ReasonNotFound           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_NOT_FOUND)
	ReasonAlreadyExists      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ALREADY_EXISTS)
	ReasonPermissionDenied   = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED)
	ReasonResourceExhausted  = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_RESOURCE_EXHAUSTED)
	ReasonFailedPrecondition = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION)
	ReasonAborted            = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_ABORTED)
	ReasonOutOfRange         = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_OUT_OF_RANGE)
	ReasonUnimplemented      = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_UNIMPLEMENTED)
	ReasonInternal           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL)
	ReasonUnavailable        = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_UNAVAILABLE)
	ReasonDataLoss           = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_DATA_LOSS)
	ReasonUnauthenticated    = reasonFromCatalog(commonerrorsv1.ErrorReason_ERROR_REASON_UNAUTHENTICATED)
)

// ReasonForCode returns the generic reason for a Connect code (fallback for
// errors that were not tagged with a specific reason).
func ReasonForCode(c connect.Code) Reason {
	switch c {
	case connect.CodeCanceled:
		return ReasonCanceled
	case connect.CodeInvalidArgument:
		return ReasonInvalidArgument
	case connect.CodeDeadlineExceeded:
		return ReasonDeadlineExceeded
	case connect.CodeNotFound:
		return ReasonNotFound
	case connect.CodeAlreadyExists:
		return ReasonAlreadyExists
	case connect.CodePermissionDenied:
		return ReasonPermissionDenied
	case connect.CodeResourceExhausted:
		return ReasonResourceExhausted
	case connect.CodeFailedPrecondition:
		return ReasonFailedPrecondition
	case connect.CodeAborted:
		return ReasonAborted
	case connect.CodeOutOfRange:
		return ReasonOutOfRange
	case connect.CodeUnimplemented:
		return ReasonUnimplemented
	case connect.CodeInternal:
		return ReasonInternal
	case connect.CodeUnavailable:
		return ReasonUnavailable
	case connect.CodeDataLoss:
		return ReasonDataLoss
	case connect.CodeUnauthenticated:
		return ReasonUnauthenticated
	case connect.CodeUnknown:
		return ReasonUnknown
	default:
		return ReasonUnknown
	}
}
