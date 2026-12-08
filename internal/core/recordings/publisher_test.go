package recordings_test

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/recordings"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func indexed(session, stream string, seq uint32, counted bool) *workerrecordingsv1.ChunkIndexed {
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	return workerrecordingsv1.ChunkIndexed_builder{
		ProjectId:        proto.String("proj1"),
		OrgId:            proto.String("org1"),
		SessionId:        proto.String(uid(session)),
		StreamId:         proto.String(uid(stream)),
		Seq:              proto.Uint32(seq),
		DistinctId:       proto.String("user-1"),
		SessionStartedAt: timestamppb.New(start),
		StreamStartedAt:  timestamppb.New(start),
		FirstEventAt:     timestamppb.New(start),
		LastEventAt:      timestamppb.New(start.Add(10 * time.Second)),
		Counted:          proto.Bool(counted),
		ReceivedAt:       timestamppb.New(start.Add(time.Minute)),
	}.Build()
}

func jetStream(t *testing.T) jetstream.JetStream {
	t.Helper()
	tn := testutil.SetupNATS(t)
	nc, err := nats.Connect(tn.URL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	return js
}

func streamMsgs(t *testing.T, js jetstream.JetStream, name string) uint64 {
	t.Helper()
	s, err := js.Stream(context.Background(), name)
	require.NoError(t, err)
	info, err := s.Info(context.Background())
	require.NoError(t, err)
	return info.State.Msgs
}

func TestIndexRecordsLandOnlyInRecordingsStream(t *testing.T) {
	if testing.Short() {
		t.Skip("needs NATS")
	}
	js := jetStream(t)
	pub := recordings.NewIndexPublisher(js)

	require.NoError(t, pub.Publish(context.Background(), indexed("s1", "t1", 0, false)))

	require.Equal(t, uint64(1), streamMsgs(t, js, "recordings"))
	require.Equal(t, uint64(0), streamMsgs(t, js, "events")) // the events writer reads all of events.>
}

func TestCountedRetryIsNotDroppedAsDuplicate(t *testing.T) {
	if testing.Short() {
		t.Skip("needs NATS")
	}
	js := jetStream(t)
	pub := recordings.NewIndexPublisher(js)
	ctx := context.Background()

	require.NoError(t, pub.Publish(ctx, indexed("s1", "t1", 4, false)))
	require.NoError(t, pub.Publish(ctx, indexed("s1", "t1", 4, true))) // the same chunk, now counting its session
	require.NoError(t, pub.Publish(ctx, indexed("s1", "t1", 4, true))) // an exact resend
	require.Equal(t, uint64(2), streamMsgs(t, js, "recordings"))
}
