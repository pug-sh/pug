package events_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/events"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// recordingJetStream keeps the EventBatch of every message published. With failAt
// set, it refuses that publish, counted from 1, and keeps nothing from it.
type recordingJetStream struct {
	jetstream.JetStream
	batches []*eventsv1.EventBatch
	failAt  int
	calls   int
}

func (r *recordingJetStream) Publish(_ context.Context, _ string, data []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	r.calls++
	if r.calls == r.failAt {
		return nil, errors.New("nats: timeout")
	}
	b := &eventsv1.EventBatch{}
	if err := proto.Unmarshal(data, b); err != nil {
		return nil, err
	}
	r.batches = append(r.batches, b)
	return &jetstream.PubAck{}, nil
}

func eventIn(month time.Time) *eventsv1.Event {
	return eventsv1.Event_builder{
		EventId:    proto.String(uuid.NewString()),
		DistinctId: proto.String("user-1"),
		SessionId:  proto.String(uuid.NewString()),
		Kind:       proto.String("purchase"),
		OccurTime:  timestamppb.New(month),
	}.Build()
}

// spanningMonths is one event in each of n calendar months from January 2015, out of
// month order, as an import of one person's history can send them.
func spanningMonths(n int) []*eventsv1.Event {
	var out []*eventsv1.Event
	for i := range n {
		// 7 shares no factor with 120, so i*7 % n visits every month once for n = 120.
		out = append(out, eventIn(time.Date(2015, time.Month(1+i*7%n), 10, 12, 0, 0, 0, time.UTC)))
	}
	return out
}

// A request whose events span more than 50 calendar months (UTC) goes out as messages of
// at most 50 months each, every event in exactly one, so the events worker can store
// each message on its own.
func TestPublish_SplitsARequestSpanningManyMonths(t *testing.T) {
	js := &recordingJetStream{}
	sent := spanningMonths(120)

	if err := events.NewPublisher(js).Publish(t.Context(), "proj-1", sent); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if len(js.batches) != 3 {
		t.Fatalf("published %d messages, want 3: 50, 50 and 20 months", len(js.batches))
	}
	var published []string
	for i, b := range js.batches {
		months := map[[2]int]bool{}
		for _, e := range b.GetEvents() {
			at := e.GetOccurTime().AsTime()
			months[[2]int{at.Year(), int(at.Month())}] = true
			published = append(published, e.GetEventId())
		}
		if len(months) > 50 || b.GetProjectId() != "proj-1" {
			t.Errorf("message %d: project %q, %d months; want proj-1 and at most 50", i, b.GetProjectId(), len(months))
		}
	}
	var want []string
	for _, e := range sent {
		want = append(want, e.GetEventId())
	}
	slices.Sort(published)
	slices.Sort(want)
	if !slices.Equal(published, want) {
		t.Fatalf("published %d event ids, want each of the %d sent once", len(published), len(want))
	}
}

// A request spanning 50 months or fewer stays one message, its events in the order sent.
func TestPublish_KeepsARequestWithinFiftyMonthsWhole(t *testing.T) {
	js := &recordingJetStream{}
	sent := spanningMonths(50)

	if err := events.NewPublisher(js).Publish(t.Context(), "proj-1", sent); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if len(js.batches) != 1 {
		t.Fatalf("published %d messages, want 1", len(js.batches))
	}
	if got := js.batches[0].GetEvents(); !slices.EqualFunc(got, sent, func(a, b *eventsv1.Event) bool { return a.GetEventId() == b.GetEventId() }) {
		t.Fatalf("published events out of the order sent")
	}
}

// When a later message of a request fails, Publish fails, so the client sends the
// request again; the messages already published are dropped then as copies.
func TestPublish_FailsWhenALaterMessageFails(t *testing.T) {
	js := &recordingJetStream{failAt: 2}

	if err := events.NewPublisher(js).Publish(t.Context(), "proj-1", spanningMonths(120)); err == nil {
		t.Fatalf("Publish succeeded with its second message refused; want an error")
	}
	if len(js.batches) != 1 {
		t.Fatalf("published %d messages, want 1: it stops at the refused one", len(js.batches))
	}
}
