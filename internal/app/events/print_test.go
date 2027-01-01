package events

import (
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsworker "github.com/pug-sh/pug/internal/app/workers/events"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

func TestOneLine(t *testing.T) {
	e := newEvent()
	e.SetSessionId("s-1")
	one := eventsworker.CheckEvent(e)
	e.SetEventId("48211")
	two := eventsworker.CheckEvent(e)

	for reason, want := range map[string]string{
		one.Error(): "session_id: must be a valid UUID",
		two.Error(): "event_id: must be a valid UUID; session_id: must be a valid UUID",
		"code: 16, message: No such column page_kind in table pug.events\n": "code: 16, message: No such column page_kind in table pug.events ",
		`clickhouse [Append]: value her address
 cannot be stored in variant column Variant(Bool) with requested type String`: "clickhouse [Append]: a value cannot be stored in variant column Variant(Bool) with requested type String",
	} {
		if got := oneLine(reason); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestNum(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 310552: "310,552", 1234567: "1,234,567"} {
		if got := num(n); got != want {
			t.Errorf("num(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestNumberList(t *testing.T) {
	numbers := make([]uint64, 12)
	for i := range numbers {
		numbers[i] = uint64(i)
	}
	if got, want := numberList(numbers), "?, 1, 2, 3, 4, 5, 6, 7, 8, 9 and 2 more"; got != want {
		t.Errorf("numberList = %q, want %q", got, want)
	}
}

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
