package recordings

import (
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
)

func validUpload() *sdkrecordingsv1.UploadRequest {
	now := time.Now()
	return sdkrecordingsv1.UploadRequest_builder{
		SessionId:        proto.String("0193b1a2-7c3d-7e4f-8a5b-6c7d8e9f0a1b"),
		StreamId:         proto.String("0193b1a2-7c3d-7e4f-8a5b-6c7d8e9f0a1c"),
		Seq:              proto.Uint32(0),
		DistinctId:       proto.String("user-1"),
		SessionStartedAt: timestamppb.New(now.Add(-time.Hour)),
		StreamStartedAt:  timestamppb.New(now.Add(-time.Hour)),
		FirstEventAt:     timestamppb.New(now.Add(-time.Minute)),
		LastEventAt:      timestamppb.New(now),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE.Enum(),
		Data:             []byte{1},
	}.Build()
}

func TestUploadRequestRules(t *testing.T) {
	v, err := protovalidate.New()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.Validate(validUpload()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for name, mutate := range map[string]func(*sdkrecordingsv1.UploadRequest){
		"session id not uuid": func(r *sdkrecordingsv1.UploadRequest) { r.SetSessionId("../x") },
		"stream id not uuid":  func(r *sdkrecordingsv1.UploadRequest) { r.SetStreamId("a/b") },
		"chunk over 1 MiB":    func(r *sdkrecordingsv1.UploadRequest) { r.SetData(make([]byte, 1048577)) },
		"missing chunk":       func(r *sdkrecordingsv1.UploadRequest) { r.ClearData() },
		"empty chunk":         func(r *sdkrecordingsv1.UploadRequest) { r.SetData([]byte{}) },
		"session older than 48h": func(r *sdkrecordingsv1.UploadRequest) {
			r.SetSessionStartedAt(timestamppb.New(time.Now().Add(-49 * time.Hour)))
		},
		"last before first": func(r *sdkrecordingsv1.UploadRequest) {
			r.SetLastEventAt(timestamppb.New(r.GetFirstEventAt().AsTime().Add(-time.Second)))
		},
		"platform unspecified": func(r *sdkrecordingsv1.UploadRequest) {
			r.SetPlatform(commonv1.RecordingPlatform_RECORDING_PLATFORM_UNSPECIFIED)
		},
		"reserved cookieless id": func(r *sdkrecordingsv1.UploadRequest) { r.SetDistinctId("cookieless-abc") },
	} {
		t.Run(name, func(t *testing.T) {
			r := proto.Clone(validUpload()).(*sdkrecordingsv1.UploadRequest)
			mutate(r)
			if v.Validate(r) == nil {
				t.Fatalf("expected an error, got nil")
			}
		})
	}
}
