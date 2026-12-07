package apperr

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("expected panic, got none")
		}
	}()
	fn()
}

func TestReasonCatalog(t *testing.T) {
	descriptor, err := protoregistry.GlobalFiles.FindDescriptorByName("common.errors.v1.ErrorReason")
	if err != nil {
		t.Fatal(err)
	}
	values := descriptor.(protoreflect.EnumDescriptor).Values()
	if zero := values.ByNumber(0); zero == nil || zero.Name() != "ERROR_REASON_UNSPECIFIED" {
		t.Fatalf("zero enum value = %v, want ERROR_REASON_UNSPECIFIED", zero)
	}
	format := regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)*$`)
	for i := range values.Len() {
		value := values.Get(i)
		if value.Number() == 0 {
			continue
		}
		name, ok := strings.CutPrefix(string(value.Name()), "ERROR_REASON_")
		if !ok || !format.MatchString(name) {
			t.Errorf("catalog entry %q must have a prefixed UPPER_SNAKE_CASE name", value.Name())
			continue
		}
		// Every nonzero catalog entry is accepted under its existing wire name.
		_ = Err(connect.CodeUnknown, Reason(name), "test")
	}
}

func TestErr_panicsOnUnregisteredReason(t *testing.T) {
	for _, reason := range []Reason{"", "bad-format", "NEVER_REGISTERED", "UNSPECIFIED", "ERROR_REASON_PROFILE_NOT_FOUND"} {
		t.Run(string(reason), func(t *testing.T) {
			assertPanics(t, func() { _ = Err(connect.CodeNotFound, reason, "x") })
		})
	}
}

func TestErr_acceptsRegisteredReason(t *testing.T) {
	// Sanity counterpart: a registered reason constructs without panicking.
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("unexpected panic for registered reason: %v", r)
		}
	}()
	_ = Err(connect.CodeNotFound, ReasonProfileNotFound, "ok")
}

func TestReasonForCode_coversConnectCodes(t *testing.T) {
	cs := []connect.Code{
		connect.CodeCanceled, connect.CodeUnknown, connect.CodeInvalidArgument,
		connect.CodeDeadlineExceeded, connect.CodeNotFound, connect.CodeAlreadyExists,
		connect.CodePermissionDenied, connect.CodeResourceExhausted,
		connect.CodeFailedPrecondition, connect.CodeAborted, connect.CodeOutOfRange,
		connect.CodeUnimplemented, connect.CodeInternal, connect.CodeUnavailable,
		connect.CodeDataLoss, connect.CodeUnauthenticated,
	}
	for _, c := range cs {
		r := ReasonForCode(c)
		if r == "" {
			t.Errorf("ReasonForCode(%v) is empty", c)
		}
		want := Reason(strings.ToUpper(c.String()))
		if r != want {
			t.Errorf("ReasonForCode(%v) = %q, want %q", c, r, want)
		}
		_ = Err(c, r, "test")
	}
}

func TestReasonForCode_defaultsToUnknown(t *testing.T) {
	// An unrecognized / out-of-range code falls through to ReasonUnknown.
	for _, c := range []connect.Code{connect.Code(0), connect.Code(99)} {
		if got := ReasonForCode(c); got != ReasonUnknown {
			t.Errorf("ReasonForCode(%d) = %q, want ReasonUnknown", c, got)
		}
	}
}

func TestErr_threadsOptionsIntoDetails(t *testing.T) {
	applied := func(s *detailSink) { s.details = append(s.details, &errdetails.ResourceInfo{ResourceType: "x"}) }
	err := Err(connect.CodeNotFound, ReasonProfileNotFound, "nope", applied)
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("want *Error, got %T", err)
	}
	if len(ae.Details()) != 1 {
		t.Fatalf("Details() len = %d, want 1", len(ae.Details()))
	}
}

func TestErr_noOptions_nilDetails(t *testing.T) {
	err := Err(connect.CodeNotFound, ReasonProfileNotFound, "nope")
	var ae *Error
	errors.As(err, &ae)
	if ae.Details() != nil {
		t.Errorf("Details() = %v, want nil", ae.Details())
	}
}

func TestErr_carriesReason(t *testing.T) {
	err := Err(connect.CodeNotFound, ReasonProfileNotFound, "profile not found")
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *Error, got %T", err)
	}
	if ae.Code() != connect.CodeNotFound || ae.Reason() != "PROFILE_NOT_FOUND" || ae.Message() != "profile not found" {
		t.Errorf("got %+v", ae)
	}
	if ae.Error() != "profile not found" {
		t.Errorf("Error() = %q", ae.Error())
	}
}
