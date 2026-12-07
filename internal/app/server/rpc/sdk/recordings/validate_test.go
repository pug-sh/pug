package recordings

import (
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
)

func validUpload() *sdkrecordingsv1.UploadRequest {
	now := time.Now()
	return &sdkrecordingsv1.UploadRequest{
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
	}
}

func TestUploadRequestRules(t *testing.T) {
	v, err := protovalidate.New()
	require.NoError(t, err)
	require.NoError(t, v.Validate(validUpload()))

	for name, mutate := range map[string]func(*sdkrecordingsv1.UploadRequest){
		"session id not uuid":    func(r *sdkrecordingsv1.UploadRequest) { r.SessionId = proto.String("../x") },
		"stream id not uuid":     func(r *sdkrecordingsv1.UploadRequest) { r.StreamId = proto.String("a/b") },
		"chunk over 1 MiB":       func(r *sdkrecordingsv1.UploadRequest) { r.Data = make([]byte, 1048577) },
		"empty chunk":            func(r *sdkrecordingsv1.UploadRequest) { r.Data = nil },
		"session older than 48h": func(r *sdkrecordingsv1.UploadRequest) { r.SessionStartedAt = timestamppb.New(time.Now().Add(-49 * time.Hour)) },
		"last before first": func(r *sdkrecordingsv1.UploadRequest) {
			r.LastEventAt = timestamppb.New(r.GetFirstEventAt().AsTime().Add(-time.Second))
		},
		"platform unspecified": func(r *sdkrecordingsv1.UploadRequest) {
			r.Platform = commonv1.RecordingPlatform_RECORDING_PLATFORM_UNSPECIFIED.Enum()
		},
		"reserved cookieless id": func(r *sdkrecordingsv1.UploadRequest) { r.DistinctId = proto.String("cookieless-abc") },
	} {
		t.Run(name, func(t *testing.T) {
			r := proto.Clone(validUpload()).(*sdkrecordingsv1.UploadRequest)
			mutate(r)
			require.Error(t, v.Validate(r))
		})
	}
}
