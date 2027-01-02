package events

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"

	"buf.build/go/protovalidate"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

// ErrBatchInProcess means a replicated stream has staged a batch with the same msg ID
// but not stored it yet. A leader change can still drop it, so the client must retry.
// Handlers should return CodeAborted.
var ErrBatchInProcess = errors.New("an identical event batch is still in flight")

// Publisher marshals events into an EventBatch and publishes to NATS.
// Used by the RPC handler to enqueue SDK-submitted events for processing.
type Publisher struct {
	producer jetstream.JetStream
}

func NewPublisher(producer jetstream.JetStream) *Publisher {
	return &Publisher{producer: producer}
}

// Publish returns NATS's answer. Duplicate means that NATS accepted the same batch in the
// last 2 minutes, as Sequence, and dropped this one.
func (p *Publisher) Publish(ctx context.Context, projectID string, events []*eventsv1.Event) (*jetstream.PubAck, error) {
	return p.publish(ctx, projectID, events, batchMsgID(projectID, events))
}

// Republish publishes events that were accepted before, under a message ID of their own:
// under the batch's usual one, NATS could drop them as a repeat.
func (p *Publisher) Republish(ctx context.Context, projectID string, events []*eventsv1.Event) (*jetstream.PubAck, error) {
	return p.publish(ctx, projectID, events, "restore:"+xid.New().String())
}

func (p *Publisher) publish(ctx context.Context, projectID string, events []*eventsv1.Event, msgID string) (*jetstream.PubAck, error) {
	batch := eventsv1.EventBatch_builder{
		ProjectId: &projectID,
		Events:    events,
	}.Build()

	if err := protovalidate.Validate(batch, protovalidate.WithFailFast()); err != nil {
		slog.ErrorContext(ctx, "event batch validation failed", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return nil, err
	}

	data, err := proto.Marshal(batch)
	if err != nil {
		slog.ErrorContext(ctx, "failed to marshal event batch", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return nil, err
	}

	ack, err := p.producer.Publish(ctx, nats.EventsIngestSubject, data, jetstream.WithMsgID(msgID))
	if err != nil {
		if nats.IsDuplicateInProcess(err) {
			slog.WarnContext(ctx, "event batch is already being stored", slogx.Error(err), slog.String("msg_id", msgID))
			return nil, ErrBatchInProcess
		}
		slog.ErrorContext(ctx, "failed to publish events to NATS", slogx.Error(err), slog.String("msg_id", msgID))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	return ack, nil
}

// batchMsgID names a batch by its events so JetStream drops a re-sent copy, such as
// one nats.go flushes from its reconnect buffer after the client already retried it.
func batchMsgID(projectID string, events []*eventsv1.Event) string {
	h := sha256.New()
	h.Write([]byte(projectID))
	for _, e := range events {
		h.Write([]byte{0})
		h.Write([]byte(e.GetEventId()))
	}
	return hex.EncodeToString(h.Sum(nil))
}
