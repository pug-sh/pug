package recordings

import (
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	recordingsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/recordings/v1"
)

// A window that ends before it starts is refused, rather than listing nothing.
func TestListRecordingsRefusesAReversedWindow(t *testing.T) {
	now := time.Now()
	req := recordingsv1.ListRecordingsRequest_builder{Filter: recordingsv1.RecordingFilter_builder{
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(now),
			To:   timestamppb.New(now.Add(-time.Hour)),
		}.Build(),
	}.Build()}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("a reversed window passed validation")
	}
}
