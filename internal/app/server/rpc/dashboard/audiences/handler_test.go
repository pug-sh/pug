package audiences

import (
	"errors"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/apperr"
	coreaudiences "github.com/pug-sh/pug/internal/core/audiences"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
)

func TestPreviewRequiresProject(t *testing.T) {
	server := NewServer(nil)
	_, err := server.Preview(t.Context(), connect.NewRequest(&audiencesv1.PreviewRequest{}))
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Code() != connect.CodeUnauthenticated {
		t.Fatalf("Preview without principal: %v", err)
	}
}

func TestAudienceErrors(t *testing.T) {
	cases := []struct {
		err  error
		code connect.Code
	}{
		{coreaudiences.ErrNotFound, connect.CodeNotFound},
		{coreaudiences.ErrChanged, connect.CodeFailedPrecondition},
		{coreaudiences.ErrInvalidRules, connect.CodeInvalidArgument},
		{coreaudiences.ErrInvalidName, connect.CodeInvalidArgument},
	}
	for _, tc := range cases {
		var appErr *apperr.Error
		if err := audienceError(t.Context(), tc.err); !errors.As(err, &appErr) || appErr.Code() != tc.code {
			t.Errorf("audienceError(%v) = %v, want %v", tc.err, err, tc.code)
		}
	}
}

func TestAudienceRequestsRequireIDsAndRevision(t *testing.T) {
	for _, msg := range []proto.Message{
		&audiencesv1.GetRequest{},
		&audiencesv1.DeleteRequest{},
	} {
		if err := protovalidate.Validate(msg); err == nil {
			t.Errorf("%T accepts a missing audience ID", msg)
		}
	}

	err := protovalidate.Validate(&audiencesv1.UpdateRequest{
		Id:   proto.String("0123456789abcdefghij"),
		Name: proto.String("Trial users"),
	})
	var validationErr *protovalidate.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("Update validation error = %v", err)
	}
	for _, violation := range validationErr.Violations {
		for _, element := range violation.Proto.GetField().GetElements() {
			if element.GetFieldName() == "revision" {
				return
			}
		}
	}
	t.Errorf("Update accepts a missing revision: %v", err)
}
