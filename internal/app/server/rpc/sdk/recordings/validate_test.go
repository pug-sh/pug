package recordings

import (
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
)

// maxChunkBytes is the most the proto lets one upload's data be.
const maxChunkBytes = 900 << 10

func validUpload() *sdkrecordingsv1.UploadRecordingChunkRequest {
	now := time.Now()
	return sdkrecordingsv1.UploadRecordingChunkRequest_builder{
		SessionId:        proto.String("0193b1a2-7c3d-7e4f-8a5b-6c7d8e9f0a1b"),
		StreamId:         proto.String("0193b1a2-7c3d-7e4f-8a5b-6c7d8e9f0a1c"),
		SequenceNumber:   proto.Int32(0),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(now.Add(-time.Hour)),
		StreamStartTime:  timestamppb.New(now.Add(-time.Hour)),
		FirstEventTime:   timestamppb.New(now.Add(-time.Minute)),
		LastEventTime:    timestamppb.New(now),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE.Enum(),
		Data:             []byte{1},
	}.Build()
}

func TestUploadRecordingChunkRequestRules(t *testing.T) {
	v, err := protovalidate.New()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.Validate(validUpload()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for name, mutate := range map[string]func(*sdkrecordingsv1.UploadRecordingChunkRequest){
		"session id not uuid": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetSessionId("../x") },
		"stream id not uuid":  func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetStreamId("a/b") },
		"chunk over 900 KiB":  func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetData(make([]byte, maxChunkBytes+1)) },
		"missing chunk":       func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.ClearData() },
		"empty chunk":         func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetData([]byte{}) },
		"session older than 48h": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetSessionStartTime(timestamppb.New(time.Now().Add(-49 * time.Hour)))
		},
		"last before first": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetLastEventTime(timestamppb.New(r.GetFirstEventTime().AsTime().Add(-time.Second)))
		},
		"platform unspecified": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetPlatform(commonv1.RecordingPlatform_RECORDING_PLATFORM_UNSPECIFIED)
		},
		"missing platform":            func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.ClearPlatform() },
		"missing trigger":             func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.ClearTrigger() },
		"missing sequence number":     func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.ClearSequenceNumber() },
		"missing distinct id":         func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.ClearDistinctId() },
		"empty distinct id":           func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDistinctId("") },
		"reserved cookieless id":      func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDistinctId("cookieless-abc") },
		"reserved crawler id":         func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDistinctId("crawler-abc") },
		"sequence number past 100000": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetSequenceNumber(100001) },
		"negative sequence number":    func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetSequenceNumber(-1) },
		"negative rage clicks":        func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetRageClickCount(-1) },
		"negative dead clicks":        func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDeadClickCount(-1) },
		"rage clicks past 10000":      func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetRageClickCount(10001) },
		"distinct id over 512 bytes": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetDistinctId(strings.Repeat("a", 513))
		},
		"page url over 2048 bytes": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetPageUrl("https://shop.example/" + strings.Repeat("a", 2048))
		},
		"session more than 24h ahead": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetSessionStartTime(timestamppb.New(time.Now().Add(25 * time.Hour)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := proto.Clone(validUpload()).(*sdkrecordingsv1.UploadRecordingChunkRequest)
			mutate(r)
			if v.Validate(r) == nil {
				t.Fatalf("expected an error, got nil")
			}
		})
	}
}

// Each limit's own value passes, so a rule tightened by one shows here.
func TestUploadRecordingChunkRequestLimitsAreInclusive(t *testing.T) {
	v, err := protovalidate.New()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for name, mutate := range map[string]func(*sdkrecordingsv1.UploadRecordingChunkRequest){
		"sequence number 100000":   func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetSequenceNumber(100000) },
		"distinct id of 512 bytes": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDistinctId(strings.Repeat("a", 512)) },
		"page url of 2048 bytes":   func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetPageUrl(strings.Repeat("a", 2048)) },
		"chunk of 900 KiB":         func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetData(make([]byte, maxChunkBytes)) },
		"session 23h ahead": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) {
			r.SetSessionStartTime(timestamppb.New(time.Now().Add(23 * time.Hour)))
		},
		"crawler in the middle": func(r *sdkrecordingsv1.UploadRecordingChunkRequest) { r.SetDistinctId("user-crawler-1") },
	} {
		t.Run(name, func(t *testing.T) {
			r := proto.Clone(validUpload()).(*sdkrecordingsv1.UploadRecordingChunkRequest)
			mutate(r)
			if err := v.Validate(r); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
