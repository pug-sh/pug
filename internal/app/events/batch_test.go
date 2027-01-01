package events

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// lateStream has one message, which is sent but arrives only after some waits in vain.
type lateStream struct {
	jetstream.Stream
	t     *testing.T
	waits int
}

func (s lateStream) CachedInfo() *jetstream.StreamInfo { return &jetstream.StreamInfo{} }

func (s lateStream) OrderedConsumer(context.Context, jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	return lateConsumer{t: s.t, waits: s.waits}, nil
}

type lateConsumer struct {
	jetstream.Consumer
	t     *testing.T
	waits int
}

func (c lateConsumer) CachedInfo() *jetstream.ConsumerInfo {
	return &jetstream.ConsumerInfo{NumPending: 1}
}

func (c lateConsumer) Info(ctx context.Context) (*jetstream.ConsumerInfo, error) {
	if _, ok := ctx.Deadline(); !ok {
		c.t.Error("the read asks NATS with no time limit, so it can wait forever")
	}
	return &jetstream.ConsumerInfo{}, nil
}

func (c lateConsumer) Messages(...jetstream.PullMessagesOpt) (jetstream.MessagesContext, error) {
	return &lateMessages{waits: c.waits}, nil
}

type lateMessages struct {
	jetstream.MessagesContext
	waits int
}

func (m *lateMessages) Stop() {}

func (m *lateMessages) Next(...jetstream.NextOpt) (jetstream.Msg, error) {
	if m.waits > 0 {
		m.waits--
		return nil, context.DeadlineExceeded
	}
	return lateMsg{}, nil
}

type lateMsg struct{ jetstream.Msg }

func (lateMsg) Subject() string      { return "" }
func (lateMsg) Headers() nats.Header { return nil }
func (lateMsg) Data() []byte         { return nil }

func (lateMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: 1}}, nil
}

// NATS counts a message as delivered once it is sent, so that none is pending doesn't say that
// all have arrived. After two waits in vain the message has expired.
func TestRead_WaitsForWhatIsOnItsWay(t *testing.T) {
	for waits, want := range map[int]int{0: 1, 1: 1, 2: 0} {
		got := 0
		for _, err := range read(t.Context(), lateStream{t: t, waits: waits}, jetstream.OrderedConsumerConfig{}, 1) {
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			got++
		}
		if got != want {
			t.Errorf("%d waits in vain: read %d messages, want %d", waits, got, want)
		}
	}
}
