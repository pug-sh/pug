package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// fakeChConn embeds a nil driver.Conn; only PrepareBatch and the stored-events lookup are
// overridden. It records the event ids of every batch sent.
type fakeChConn struct {
	driver.Conn
	prepareErr   error
	appendErr    map[string]error
	sendErr      error
	lookupErr    error
	lookupStalls bool       // until the lookup's own deadline
	found        []foundRow // what the lookup answers
	lookups      int
	prepared     int
	sent         [][]string
}

func (f *fakeChConn) Query(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
	f.lookups++
	if f.lookupStalls {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	return &fakeRows{rows: f.found}, nil
}

func (f *fakeChConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	f.prepared++
	return &fakeBatch{conn: f}, nil
}

type fakeBatch struct {
	driver.Batch
	conn *fakeChConn
	ids  []string
	done bool
}

func (b *fakeBatch) Append(v ...any) error {
	id := v[0].(string)
	if err := b.conn.appendErr[id]; err != nil {
		return err
	}
	b.ids = append(b.ids, id)
	return nil
}

func (b *fakeBatch) Send() error {
	b.done = true
	if b.conn.sendErr != nil {
		return b.conn.sendErr
	}
	b.conn.sent = append(b.conn.sent, b.ids)
	return nil
}

func (b *fakeBatch) Abort() error { b.done = true; return nil }
func (b *fakeBatch) IsSent() bool { return b.done }

func eventID(n int) string { return fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", n) }

// message is one marshalled EventBatch holding an event per id.
func message(t *testing.T, projectID string, ids ...string) []byte {
	t.Helper()
	b := eventsv1.EventBatch_builder{}
	if projectID != "" {
		b.ProjectId = proto.String(projectID)
	}
	for _, id := range ids {
		b.Events = append(b.Events, eventsv1.Event_builder{
			EventId:    proto.String(id),
			DistinctId: proto.String("user-1"),
			Kind:       proto.String("page_view"),
			OccurTime:  timestamppb.Now(),
			SessionId:  proto.String("550e8400-e29b-41d4-a716-446655440001"),
		}.Build())
	}
	data, err := proto.Marshal(b.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return data
}

func TestProcessBatch_OneInsertForEveryMessage(t *testing.T) {
	conn := &fakeChConn{}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), []Message{
		{Data: message(t, "proj-a", eventID(1))},
		{Data: message(t, "proj-b", eventID(2), eventID(3))},
		{Data: message(t, "proj-a", eventID(4))},
	})

	for i, err := range errs {
		if err != nil {
			t.Errorf("errs[%d] = %v, want nil", i, err)
		}
	}
	want := [][]string{{eventID(1), eventID(2), eventID(3), eventID(4)}}
	if conn.prepared != 1 || !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Fatalf("prepared %d, sent %v; want one insert of %v", conn.prepared, conn.sent, want)
	}
}

// A message that can never be stored gets a PermanentError; the rest still insert.
func TestProcessBatch_BadMessagesArePermanentAlone(t *testing.T) {
	conn := &fakeChConn{}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), []Message{
		{Data: []byte("not-proto")},
		{Data: message(t, "", eventID(1))}, // no project_id
		{Data: message(t, "proj-a", eventID(2))},
	})

	for i := range 2 {
		if !natsworker.IsPermanentError(errs[i]) {
			t.Errorf("errs[%d] = %v, want a PermanentError", i, errs[i])
		}
	}
	if errs[2] != nil {
		t.Errorf("errs[2] = %v, want nil", errs[2])
	}
	if want := [][]string{{eventID(2)}}; !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Fatalf("sent %v, want %v", conn.sent, want)
	}
}

// An Append failure voids the ClickHouse batch, so the batch is rebuilt without each
// message whose row failed, and each of those goes to the DLQ on its first delivery.
func TestProcessBatch_AppendErrorRebuildsWithoutTheMessage(t *testing.T) {
	wantErr := errors.New("variant slot mismatch")
	conn := &fakeChConn{appendErr: map[string]error{eventID(3): wantErr, eventID(5): wantErr}}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), []Message{
		{Data: message(t, "proj-a", eventID(1))},
		{Data: message(t, "proj-a", eventID(2), eventID(3))},
		{Data: message(t, "proj-b", eventID(4))},
		{Data: message(t, "proj-b", eventID(5))},
	})

	for _, i := range []int{1, 3} {
		if !natsworker.IsPermanentError(errs[i]) || !errors.Is(errs[i], wantErr) {
			t.Errorf("errs[%d] = %v, want a PermanentError wrapping %v", i, errs[i], wantErr)
		}
	}
	if errs[0] != nil || errs[2] != nil {
		t.Errorf("errs = %v, want nil for the other messages", errs)
	}
	if want := [][]string{{eventID(1), eventID(4)}}; conn.prepared != 3 || !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Fatalf("prepared %d, sent %v; want a rebuilt insert of %v", conn.prepared, conn.sent, want)
	}
}

// A failed insert is retried for every message it held, and never dead-letters one on
// its first delivery.
func TestProcessBatch_InsertErrorIsRetryableForEveryMessage(t *testing.T) {
	for name, conn := range map[string]*fakeChConn{
		"prepare": {prepareErr: errors.New("connection refused")},
		"send":    {sendErr: errors.New("connection reset")},
	} {
		t.Run(name, func(t *testing.T) {
			errs := NewProcessor(conn).ProcessBatch(context.Background(), []Message{
				{Data: []byte("not-proto")},
				{Data: message(t, "proj-a", eventID(1))},
				{Data: message(t, "proj-b", eventID(2))},
			})

			if !natsworker.IsPermanentError(errs[0]) {
				t.Errorf("errs[0] = %v, want a PermanentError", errs[0])
			}
			for i := 1; i < 3; i++ {
				if errs[i] == nil || natsworker.IsPermanentError(errs[i]) {
					t.Errorf("errs[%d] = %v, want a retryable error", i, errs[i])
				}
			}
		})
	}
}

func TestProcessBatch_EmptyMessageNeedsNoInsert(t *testing.T) {
	conn := &fakeChConn{}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), []Message{{Data: message(t, "proj-a")}})

	if errs[0] != nil {
		t.Fatalf("errs[0] = %v, want nil", errs[0])
	}
	if conn.prepared != 0 {
		t.Fatalf("prepared %d batches, want none", conn.prepared)
	}
}
