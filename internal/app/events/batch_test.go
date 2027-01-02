package events

import (
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// The worker refuses the whole of a batch that names no project, or that it can't read.
func TestNewBatch_SaysWhyNothingCanBeDone(t *testing.T) {
	event := eventsv1.Event_builder{Kind: proto.String("signup"), OccurTime: timestamppb.Now()}.Build()
	nameless, err := proto.Marshal(eventsv1.EventBatch_builder{Events: []*eventsv1.Event{event}}.Build())
	if err != nil {
		t.Fatal(err)
	}
	for want, data := range map[string][]byte{"names no project": nameless, "can't be read: proto: cannot parse invalid wire-format data": {0xff}} {
		if b := fromDLQ(&jetstream.RawStreamMsg{Data: data}); b.broken != want {
			t.Errorf("broken = %q, want %q", b.broken, want)
		}
	}
}
