package dlq

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"
)

const (
	// AtOnce is how many requests go to NATS at once.
	AtOnce = 32

	readAhead = 32 << 20 // NATS cuts off a client that falls 64 MB behind

	// Until a read asks whether anything is left. nats.go replaces a consumer that is gone after 10
	// seconds of silence within one wait, so this has to be longer.
	quiet = 15 * time.Second
)

// Read yields the messages from where cfg starts to the one numbered last. Its consumer is its
// own, so it takes none away from a worker.
func Read(ctx context.Context, stream jetstream.Stream, cfg jetstream.OrderedConsumerConfig, last uint64) iter.Seq2[*jetstream.RawStreamMsg, error] {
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

// Failure is what the DLQ says about a message besides its content.
type Failure struct {
	Place  uint64 // in the DLQ
	MsgID  string
	At     time.Time
	Tries  string
	Reason string
}

// Number is the place in its own stream of a message in the DLQ, or 0 if that doesn't say.
func Number(msg *jetstream.RawStreamMsg) uint64 {
	n, _ := strconv.ParseUint(msg.Header.Get("stream_sequence"), 10, 64)
	return n
}

// Failures has what the DLQ says from its message numbered first on, by each message's number.
func (q *Queue) Failures(ctx context.Context, first uint64) (map[uint64]Failure, error) {
	info, err := LookUp(ctx, q.DLQ)
	if err != nil {
		return nil, err
	}
	found := map[uint64]Failure{}
	if info.State.LastSeq < first {
		return found, nil
	}
	for msg, err := range Read(ctx, q.DLQ, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   first,
		HeadersOnly:   true,
	}, info.State.LastSeq) {
		if err != nil {
			return nil, err
		}
		if n := Number(msg); n != 0 {
			found[n] = Failure{
				Place:  msg.Sequence,
				MsgID:  msg.Header.Get(jetstream.MsgIDHeader),
				At:     msg.Time,
				Tries:  msg.Header.Get("delivery_count"),
				Reason: Reason(msg),
			}
		}
	}
	return found, nil
}

// Full says whether NATS may have refused to put a message in the DLQ, for want of room.
func (q *Queue) Full() bool {
	info := q.DLQ.CachedInfo()
	return info.Config.MaxBytes > 0 && int64(info.State.Bytes)+q.NATS.MaxPayload() > info.Config.MaxBytes
}

// Remove takes messages out of the DLQ, by their places in it.
func (q *Queue) Remove(ctx context.Context, places []uint64) error {
	return Together(ctx, len(places), func(ctx context.Context, i int) error {
		err := q.DLQ.DeleteMsg(ctx, places[i])
		if err == nil {
			return nil
		}
		// NATS refuses to delete what expired meanwhile.
		if _, getErr := q.DLQ.GetMsg(ctx, places[i]); errors.Is(getErr, jetstream.ErrMsgNotFound) {
			return nil
		}
		return fmt.Errorf("remove a message from the DLQ: %w", err)
	})
}

func LookUp(ctx context.Context, stream jetstream.Stream) (*jetstream.StreamInfo, error) {
	info, err := stream.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("look up the %s stream: %w", stream.CachedInfo().Config.Name, err)
	}
	return info, nil
}

// Together calls fn for each of 0 to n-1, AtOnce at a time.
func Together(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(AtOnce)
	for i := range n {
		g.Go(func() error { return fn(ctx, i) })
	}
	return g.Wait()
}
