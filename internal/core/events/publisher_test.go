package events_test

import (
	"context"
	"errors"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/core/events"
	natsdep "github.com/pug-sh/pug/internal/deps/nats"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A batch that breaks several rules is refused naming the first, and nothing is
// published: the nil producer would panic.
func TestPublisherRefusesWithTheFirstBrokenRule(t *testing.T) {
	bad := eventsv1.Event_builder{Kind: proto.String("a b")}.Build()
	_, err := events.NewPublisher(nil).Publish(context.Background(), "proj-1", []*eventsv1.Event{bad, bad})
	vErr, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !ok || len(vErr.Violations) != 1 {
		t.Fatalf("err = %v, want one broken rule", err)
	}
}

func TestPublisher(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	natsTest := testutil.SetupNATS(t)
	ctx := context.Background()

	nc, err := natsgo.Connect(natsTest.URL)
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("create JetStream: %v", err)
	}

	publisher := events.NewPublisher(js)

	t.Run("publish valid batch", func(t *testing.T) {
		_, err := publisher.Publish(ctx, "proj-1", []*eventsv1.Event{
			eventsv1.Event_builder{
				EventId:    proto.String(uuid.NewString()),
				DistinctId: proto.String("user-1"),
				SessionId:  proto.String(uuid.NewString()),
				Kind:       proto.String("page_view"),
				OccurTime:  timestamppb.Now(),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}

		// Verify message was published by consuming it.
		cons, err := js.CreateConsumer(ctx, "events", jetstream.ConsumerConfig{
			FilterSubject: natsdep.EventsIngestSubject,
		})
		if err != nil {
			t.Fatalf("create consumer: %v", err)
		}

		msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(5_000_000_000))
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		var received int
		for msg := range msgs.Messages() {
			var batch eventsv1.EventBatch
			if err := proto.Unmarshal(msg.Data(), &batch); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if batch.GetProjectId() != "proj-1" {
				t.Errorf("ProjectId = %q, want %q", batch.GetProjectId(), "proj-1")
			}
			if len(batch.GetEvents()) != 1 {
				t.Errorf("events count = %d, want 1", len(batch.GetEvents()))
			}
			if batch.GetEvents()[0].GetEventId() == "" {
				t.Error("EventId should not be empty")
			}
			received++
		}
		if received != 1 {
			t.Errorf("received %d messages, want 1", received)
		}
	})

	t.Run("publish multiple events", func(t *testing.T) {
		_, err := publisher.Publish(ctx, "proj-2", []*eventsv1.Event{
			eventsv1.Event_builder{EventId: proto.String(uuid.NewString()), DistinctId: proto.String("user-1"), SessionId: proto.String(uuid.NewString()), Kind: proto.String("click"), OccurTime: timestamppb.Now()}.Build(),
			eventsv1.Event_builder{EventId: proto.String(uuid.NewString()), DistinctId: proto.String("user-2"), SessionId: proto.String(uuid.NewString()), Kind: proto.String("purchase"), OccurTime: timestamppb.Now()}.Build(),
		})
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
	})

	t.Run("empty project ID fails validation", func(t *testing.T) {
		_, err := publisher.Publish(ctx, "", []*eventsv1.Event{
			eventsv1.Event_builder{EventId: proto.String(uuid.NewString()), DistinctId: proto.String("user-1"), SessionId: proto.String(uuid.NewString()), Kind: proto.String("test"), OccurTime: timestamppb.Now()}.Build(),
		})
		if err == nil {
			t.Fatal("expected validation error for empty project ID, got nil")
		}
	})

	t.Run("re-sent batch is stored once", func(t *testing.T) {
		stream, err := js.Stream(ctx, "events")
		if err != nil {
			t.Fatalf("get stream: %v", err)
		}
		before, err := stream.Info(ctx)
		if err != nil {
			t.Fatalf("stream info: %v", err)
		}

		batch := []*eventsv1.Event{
			eventsv1.Event_builder{EventId: proto.String(uuid.NewString()), DistinctId: proto.String("user-1"), SessionId: proto.String(uuid.NewString()), Kind: proto.String("click"), OccurTime: timestamppb.Now()}.Build(),
		}
		first, err := publisher.Publish(ctx, "proj-3", batch)
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
		again, err := publisher.Publish(ctx, "proj-3", batch)
		if err != nil {
			t.Fatalf("Publish again: %v", err)
		}
		if first.Duplicate || !again.Duplicate || again.Sequence != first.Sequence {
			t.Errorf("acks = %+v, then %+v, want the second to be a duplicate of the first", first, again)
		}

		after, err := stream.Info(ctx)
		if err != nil {
			t.Fatalf("stream info: %v", err)
		}
		if got := after.State.Msgs - before.State.Msgs; got != 1 {
			t.Errorf("stored %d messages, want 1", got)
		}
	})

	t.Run("republished batch is stored again", func(t *testing.T) {
		batch := []*eventsv1.Event{
			eventsv1.Event_builder{EventId: proto.String(uuid.NewString()), DistinctId: proto.String("user-1"), SessionId: proto.String(uuid.NewString()), Kind: proto.String("click"), OccurTime: timestamppb.Now()}.Build(),
		}
		last, err := publisher.Publish(ctx, "proj-4", batch)
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
		for range 2 {
			ack, err := publisher.Republish(ctx, "proj-4", batch)
			if err != nil {
				t.Fatalf("Republish: %v", err)
			}
			if ack.Duplicate || ack.Sequence <= last.Sequence {
				t.Errorf("ack = %+v, want a message of its own after %d", ack, last.Sequence)
			}
			last = ack
		}
	})
}
