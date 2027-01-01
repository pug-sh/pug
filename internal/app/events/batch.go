package events

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

const (
	readAhead = 32 << 20 // NATS cuts off a client that falls 64 MB behind
	atOnce    = 32       // requests to NATS

	// Until a read asks whether anything is left. nats.go replaces a consumer that is gone after 10
	// seconds of silence within one wait, so this has to be longer.
	quiet = 15 * time.Second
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
		b.broken = "can't be read: " + oneLine(err.Error())
		return b
	}
	b.projectID, b.events = content.GetProjectId(), content.GetEvents()
	if b.projectID == "" {
		b.broken = "names no project"
	}
	return b
}

func fromDLQ(msg *jetstream.RawStreamMsg) *batch {
	return newBatch(ref{number: numberOf(msg), dlq: msg.Sequence}, msg)
}

func numberOf(msg *jetstream.RawStreamMsg) uint64 {
	n, _ := strconv.ParseUint(msg.Header.Get("stream_sequence"), 10, 64)
	return n
}

// read yields the messages from where cfg starts to the one numbered last. Its consumer is its
// own, so it takes none away from the worker.
func read(ctx context.Context, stream jetstream.Stream, cfg jetstream.OrderedConsumerConfig, last uint64) iter.Seq2[*jetstream.RawStreamMsg, error] {
	return func(yield func(*jetstream.RawStreamMsg, error) bool) {
		if err := readTo(ctx, stream, cfg, last, yield); err != nil {
			yield(nil, fmt.Errorf("read the %s stream: %w", stream.CachedInfo().Config.Name, err))
		}
	}
}

func readTo(ctx context.Context, stream jetstream.Stream, cfg jetstream.OrderedConsumerConfig, last uint64, yield func(*jetstream.RawStreamMsg, error) bool) error {
	cfg.MaxResetAttempts = 5
	cons, err := stream.OrderedConsumer(ctx, cfg)
	if err != nil {
		return err
	}
	if cons.CachedInfo().NumPending == 0 {
		return nil
	}
	msgs, err := cons.Messages(jetstream.PullMaxBytes(readAhead))
	if err != nil {
		return err
	}
	defer msgs.Stop()
	next := func() (jetstream.Msg, error) {
		ctx, cancel := context.WithTimeout(ctx, quiet)
		defer cancel()
		return msgs.Next(jetstream.NextContext(ctx))
	}
	for idle := false; ; {
		msg, err := next()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			// The rest can have expired since. Or it is on its way, which NATS doesn't count as
			// pending, so this asks twice.
			pending, err := pendingOf(ctx, cons)
			if err != nil {
				return err
			}
			if pending == 0 && idle {
				return nil
			}
			idle = pending == 0
			continue
		}
		idle = false
		if err != nil {
			return err
		}
		meta, err := msg.Metadata()
		if err != nil {
			return err
		}
		if meta.Sequence.Stream > last {
			return nil
		}
		more := yield(&jetstream.RawStreamMsg{
			Subject:  msg.Subject(),
			Sequence: meta.Sequence.Stream,
			Header:   msg.Headers(),
			Data:     msg.Data(),
			Time:     meta.Timestamp,
		}, nil)
		if !more || meta.Sequence.Stream == last || meta.NumPending == 0 {
			return nil
		}
	}
}

// pendingOf gives NATS 5 seconds to answer. An ordered consumer's Info has no limit of its own, and
// waits forever if the connection is lost meanwhile.
func pendingOf(ctx context.Context, cons jetstream.Consumer) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := cons.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.NumPending, nil
}

type failure struct {
	dlq    uint64
	msgID  string
	at     time.Time
	tries  string
	reason string
}

// failures has what the DLQ says from its message numbered first on, by the batch's number.
func (c *CLI) failures(ctx context.Context, first uint64) (map[uint64]failure, error) {
	info, err := lookUp(ctx, c.dlq)
	if err != nil {
		return nil, err
	}
	found := map[uint64]failure{}
	if info.State.LastSeq < first {
		return found, nil
	}
	for msg, err := range read(ctx, c.dlq, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   first,
		HeadersOnly:   true,
	}, info.State.LastSeq) {
		if err != nil {
			return nil, err
		}
		if n := numberOf(msg); n != 0 {
			found[n] = failure{
				dlq:    msg.Sequence,
				msgID:  msg.Header.Get(jetstream.MsgIDHeader),
				at:     msg.Time,
				tries:  msg.Header.Get("delivery_count"),
				reason: oneLine(msg.Header.Get("error_reason")),
			}
		}
	}
	return found, nil
}

// load returns nil for a batch that NATS no longer has.
func (c *CLI) load(ctx context.Context, refs []ref) ([]*batch, error) {
	batches := make([]*batch, len(refs))
	err := together(ctx, len(refs), func(ctx context.Context, i int) error {
		stream, seq := c.accepted, refs[i].number
		if refs[i].dlq != 0 {
			stream, seq = c.dlq, refs[i].dlq
		}
		msg, err := stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get batch %s from NATS: %w", numberText(refs[i].number), err)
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
	msg, err := c.accepted.GetMsg(ctx, b.number)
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

func (c *CLI) remove(ctx context.Context, dlq []uint64) error {
	return together(ctx, len(dlq), func(ctx context.Context, i int) error {
		err := c.dlq.DeleteMsg(ctx, dlq[i])
		if err == nil {
			return nil
		}
		// NATS refuses to delete what expired meanwhile.
		if _, getErr := c.dlq.GetMsg(ctx, dlq[i]); errors.Is(getErr, jetstream.ErrMsgNotFound) {
			return nil
		}
		return fmt.Errorf("remove a batch from the DLQ: %w", err)
	})
}

func lookUp(ctx context.Context, stream jetstream.Stream) (*jetstream.StreamInfo, error) {
	info, err := stream.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("look up the %s stream: %w", stream.CachedInfo().Config.Name, err)
	}
	return info, nil
}

func together(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(atOnce)
	for i := range n {
		g.Go(func() error { return fn(ctx, i) })
	}
	return g.Wait()
}
