package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/dlq"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

type ref struct {
	number uint64 // place in the events stream, or 0 if the DLQ's copy doesn't say
	dlq    uint64 // place in the DLQ, or 0 if it isn't there
	size   int
}

type batch struct {
	ref
	msgID     string
	accepted  time.Time // see acceptedAt
	lookedUp  bool
	projectID string
	events    []*eventsv1.Event
	verdicts  []verdict // of each event, by compare
	broken    string    // why nothing can be done with the batch, or empty
}

func newBatch(r ref, msg *jetstream.RawStreamMsg) *batch {
	r.size = len(msg.Data)
	b := &batch{ref: r, msgID: msg.Header.Get(jetstream.MsgIDHeader)}
	if r.dlq == 0 {
		b.accepted = msg.Time
	}
	var content eventsv1.EventBatch
	if err := proto.Unmarshal(msg.Data, &content); err != nil {
		b.broken = "can't be read: " + dlq.OneLine(err.Error())
		return b
	}
	b.projectID, b.events = content.GetProjectId(), content.GetEvents()
	if b.projectID == "" {
		b.broken = "names no project"
	}
	return b
}

func fromDLQ(msg *jetstream.RawStreamMsg) *batch {
	return newBatch(ref{number: dlq.Number(msg), dlq: msg.Sequence}, msg)
}

// load returns nil for a batch that NATS no longer has.
func (c *CLI) load(ctx context.Context, refs []ref) ([]*batch, error) {
	batches := make([]*batch, len(refs))
	err := dlq.Together(ctx, len(refs), func(ctx context.Context, i int) error {
		stream, seq := c.Accepted, refs[i].number
		if refs[i].dlq != 0 {
			stream, seq = c.DLQ, refs[i].dlq
		}
		msg, err := stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get batch %s from NATS: %w", dlq.NumberText(refs[i].number), err)
		}
		batches[i] = newBatch(refs[i], msg)
		return nil
	})
	return batches, err
}

// acceptedAt asks the events stream when b was accepted, which the DLQ's copy doesn't say. It is
// the zero time if NATS no longer knows.
func (c *CLI) acceptedAt(ctx context.Context, b *batch) (time.Time, error) {
	if !b.accepted.IsZero() || b.lookedUp || b.number == 0 {
		return b.accepted, nil
	}
	b.lookedUp = true
	msg, err := c.Accepted.GetMsg(ctx, b.number)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("ask NATS when batch %d was accepted: %w", b.number, err)
	}
	// The number is another batch's if the stream was made anew since.
	if msg.Header.Get(jetstream.MsgIDHeader) == b.msgID {
		b.accepted = msg.Time
	}
	return b.accepted, nil
}
