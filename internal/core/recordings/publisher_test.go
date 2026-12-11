package recordings_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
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
		SequenceNumber:   proto.Int32(int32(seq)),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(start),
		StreamStartTime:  timestamppb.New(start),
		FirstEventTime:   timestamppb.New(start),
		LastEventTime:    timestamppb.New(start.Add(10 * time.Second)),
		Counted:          proto.Bool(counted),
		ReceiveTime:      timestamppb.New(start.Add(time.Minute)),
	}.Build()
}

func jetStream(t *testing.T) jetstream.JetStream {
	t.Helper()
	tn := testutil.SetupNATS(t)
	nc, err := nats.Connect(tn.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return js
}

func streamMsgs(t *testing.T, js jetstream.JetStream, name string) uint64 {
	t.Helper()
	s, err := js.Stream(context.Background(), name)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	info, err := s.Info(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return info.State.Msgs
}

func TestIndexRecordsLandOnlyInRecordingsStream(t *testing.T) {
	if testing.Short() {
		t.Skip("needs NATS")
	}
	js := jetStream(t)
	pub := recordings.NewIndexPublisher(js)

	if err := pub.Publish(context.Background(), indexed("s1", "t1", 0, false)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got, want := streamMsgs(t, js, "recordings"), uint64(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// the events writer reads all of events.>
	if got, want := streamMsgs(t, js, "events"), uint64(0); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCountedRetryIsNotDroppedAsDuplicate(t *testing.T) {
	if testing.Short() {
		t.Skip("needs NATS")
	}
	js := jetStream(t)
	pub := recordings.NewIndexPublisher(js)
	ctx := context.Background()

	if err := pub.Publish(ctx, indexed("s1", "t1", 4, false)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// the same chunk, now counting its session
	if err := pub.Publish(ctx, indexed("s1", "t1", 4, true)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// an exact resend
	if err := pub.Publish(ctx, indexed("s1", "t1", 4, true)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := streamMsgs(t, js, "recordings"), uint64(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
