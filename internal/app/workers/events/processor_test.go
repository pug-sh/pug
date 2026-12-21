package events

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// fakeChConn embeds a nil driver.Conn; only PrepareBatch is overridden. It records the
// event ids of every batch stored.
type fakeChConn struct {
	driver.Conn
	prepareErr error
	appendErr  map[string]error
	// refuse makes the server refuse a batch holding one of these event ids, as
	// ClickHouse refuses rows it can't store.
	refuse map[string]bool
	// sendErr fails every Send after the first sendErrAfter.
	sendErr      error
	sendErrAfter int
	prepared     int
	sends        int
	sent         [][]string
}

// stored is the sorted event ids of every batch stored.
func (f *fakeChConn) stored() []string {
	return slices.Sorted(slices.Values(slices.Concat(f.sent...)))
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
	c := b.conn
	c.sends++
	if c.sendErr != nil && c.sends > c.sendErrAfter {
		return c.sendErr
	}
	for _, id := range b.ids {
		if c.refuse[id] {
			return &ch.Exception{Code: 252, Name: "DB::Exception", Message: "Too many partitions for single INSERT block (more than 100)"}
		}
	}
	c.sent = append(c.sent, b.ids)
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
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
		message(t, "proj-a", eventID(1)),
		message(t, "proj-b", eventID(2), eventID(3)),
		message(t, "proj-a", eventID(4)),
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
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
		[]byte("not-proto"),
		message(t, "", eventID(1)), // no project_id
		message(t, "proj-a", eventID(2)),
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
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
		message(t, "proj-a", eventID(1)),
		message(t, "proj-a", eventID(2), eventID(3)),
		message(t, "proj-b", eventID(4)),
		message(t, "proj-b", eventID(5)),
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
			errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
				[]byte("not-proto"),
				message(t, "proj-a", eventID(1)),
				message(t, "proj-b", eventID(2)),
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
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{message(t, "proj-a")})

	if errs[0] != nil {
		t.Fatalf("errs[0] = %v, want nil", errs[0])
	}
	if conn.prepared != 0 {
		t.Fatalf("prepared %d batches, want none", conn.prepared)
	}
}

// A message whose rows ClickHouse refuses fails alone, and is retried rather than
// dead-lettered; the messages fetched with it are stored.
func TestProcessBatch_RefusedMessageFailsAlone(t *testing.T) {
	conn := &fakeChConn{refuse: map[string]bool{eventID(3): true}}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
		message(t, "proj-a", eventID(1)),
		message(t, "proj-b", eventID(2), eventID(3)),
		message(t, "proj-c", eventID(4)),
	})

	if errs[0] != nil || errs[2] != nil {
		t.Errorf("errs = %v, want nil for the messages ClickHouse accepts", errs)
	}
	if _, ok := errors.AsType[*ch.Exception](errs[1]); !ok || natsworker.IsPermanentError(errs[1]) {
		t.Errorf("errs[1] = %v, want ClickHouse's refusal, retryable", errs[1])
	}
	if got, want := conn.stored(), []string{eventID(1), eventID(4)}; !slices.Equal(got, want) {
		t.Fatalf("stored %v, want %v", got, want)
	}
}

// However many refused messages one project sends, the other projects in the fetch are
// stored on this delivery, within the fetch's 32 inserts.
func TestProcessBatch_RefusalFreesOtherProjects(t *testing.T) {
	conn := &fakeChConn{refuse: map[string]bool{}}
	var data [][]byte
	var accepted []string
	for i := range 250 {
		id := eventID(i)
		if i%5 == 4 {
			data = append(data, message(t, fmt.Sprintf("proj-other-%d", i/5%5), id))
			accepted = append(accepted, id)
			continue
		}
		conn.refuse[id] = true
		data = append(data, message(t, "proj-bulk", id))
	}

	errs := NewProcessor(conn).ProcessBatch(context.Background(), data)

	for i, err := range errs {
		if refused := i%5 != 4; refused != (err != nil) || natsworker.IsPermanentError(err) {
			t.Fatalf("errs[%d] = %v, want a retryable error only for a refused message", i, err)
		}
	}
	if got := conn.stored(); !slices.Equal(got, accepted) {
		t.Fatalf("stored %d events, want the %d other projects sent", len(got), len(accepted))
	}
	if conn.sends > 32 {
		t.Fatalf("sent %d inserts, want at most 32", conn.sends)
	}
}

// When ClickHouse refuses every insert, the split gives up after 32 and every message is
// retried.
func TestProcessBatch_SplitStopsAtTheInsertBudget(t *testing.T) {
	conn := &fakeChConn{refuse: map[string]bool{}}
	var data [][]byte
	for i := range 250 {
		conn.refuse[eventID(i)] = true
		data = append(data, message(t, fmt.Sprintf("proj-%d", i%25), eventID(i)))
	}

	errs := NewProcessor(conn).ProcessBatch(context.Background(), data)

	for i, err := range errs {
		if err == nil || natsworker.IsPermanentError(err) {
			t.Fatalf("errs[%d] = %v, want a retryable error", i, err)
		}
	}
	if conn.sends > 32 {
		t.Fatalf("sent %d inserts, want at most 32", conn.sends)
	}
}

// Only ClickHouse refusing the rows it was sent is split: an insert that got no answer
// or was refused before its rows were sent is retried whole.
func TestProcessBatch_OnlyARefusalIsSplit(t *testing.T) {
	for name, tc := range map[string]struct {
		conn      *fakeChConn
		wantSends int
	}{
		"no answer":           {conn: &fakeChConn{sendErr: io.ErrUnexpectedEOF}, wantSends: 1},
		"refused before send": {conn: &fakeChConn{prepareErr: &ch.Exception{Code: 202, Message: "Too many simultaneous queries"}}, wantSends: 0},
	} {
		t.Run(name, func(t *testing.T) {
			errs := NewProcessor(tc.conn).ProcessBatch(context.Background(), [][]byte{
				message(t, "proj-a", eventID(1)),
				message(t, "proj-b", eventID(2)),
			})

			for i, err := range errs {
				if err == nil || natsworker.IsPermanentError(err) {
					t.Errorf("errs[%d] = %v, want a retryable error", i, err)
				}
			}
			if tc.conn.sends != tc.wantSends {
				t.Fatalf("sent %d inserts, want %d", tc.conn.sends, tc.wantSends)
			}
		})
	}
}

// An insert that gets no answer partway through a split ends it: the messages not yet
// stored are retried, not sent again now.
func TestProcessBatch_UnansweredInsertEndsTheSplit(t *testing.T) {
	conn := &fakeChConn{refuse: map[string]bool{eventID(1): true}, sendErr: io.ErrUnexpectedEOF, sendErrAfter: 1}
	errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
		message(t, "proj-a", eventID(1)),
		message(t, "proj-b", eventID(2)),
		message(t, "proj-c", eventID(3)),
		message(t, "proj-d", eventID(4)),
	})

	for i, err := range errs {
		if err == nil || natsworker.IsPermanentError(err) {
			t.Errorf("errs[%d] = %v, want a retryable error", i, err)
		}
	}
	if conn.sends != 2 || len(conn.sent) != 0 {
		t.Fatalf("sent %d inserts, stored %v; want the refused one and the first half only", conn.sends, conn.sent)
	}
}

// An insert refused for the server's state rather than its rows (overloaded, read-only,
// out of disk, cut short, or behind on merges) is retried whole, never split: smaller
// inserts would fail the same way, only more often.
func TestProcessBatch_ServerStateRefusalIsNotSplit(t *testing.T) {
	for name, refusal := range map[string]*ch.Exception{
		"memory limit":     {Code: 241, Message: "Memory limit (total) exceeded: would use 9.31 GiB"},
		"too many queries": {Code: 202, Message: "Too many simultaneous queries. Maximum: 100"},
		"timeout":          {Code: 159, Message: "Timeout exceeded: elapsed 20.1 seconds"},
		"socket timeout":   {Code: 209, Message: "Timeout exceeded while reading from socket"},
		"readonly":         {Code: 164, Message: "Cannot execute query in readonly mode"},
		"table read-only":  {Code: 242, Message: "Table is in readonly mode"},
		"no disk space":    {Code: 243, Message: "Cannot reserve 1.00 MiB, not enough space"},
		"cancelled":        {Code: 394, Message: "Query was cancelled"},
		"keeper":           {Code: 999, Message: "Coordination::Exception: Connection loss"},
		"merge backlog":    {Code: 252, Message: "Too many parts (3001 with average size of 1.20 KiB) in table 'default.events'. Merges are processing significantly slower than inserts"},
		"parts in total":   {Code: 252, Message: "Too many parts (100001) in all partitions in total in table 'default.events'. This indicates wrong choice of partition key."},
		"inactive parts":   {Code: 252, Message: "Too many inactive parts (2000) in table 'default.events'. Parts cleaning are processing significantly slower than inserts"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &fakeChConn{sendErr: refusal}
			errs := NewProcessor(conn).ProcessBatch(context.Background(), [][]byte{
				message(t, "proj-a", eventID(1)),
				message(t, "proj-b", eventID(2)),
				message(t, "proj-c", eventID(3)),
			})

			for i, err := range errs {
				if err == nil || natsworker.IsPermanentError(err) {
					t.Errorf("errs[%d] = %v, want a retryable error", i, err)
				}
			}
			if conn.sends != 1 {
				t.Fatalf("sent %d inserts, want the 1 ClickHouse refused", conn.sends)
			}
		})
	}
}
