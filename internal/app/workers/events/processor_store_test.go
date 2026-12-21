package events

import (
	"errors"
	"net/url"
	"slices"
	"testing"
	"time"

	clickhouse "github.com/ClickHouse/clickhouse-go/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// Messages from several projects land as one part, each event with its own properties.
func TestProcessBatch_StoresEveryMessageInOneInsert(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	occur := timestamppb.New(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC))
	event := func(id string, plan string) *eventsv1.Event {
		return eventsv1.Event_builder{
			EventId:    proto.String(id),
			DistinctId: proto.String("user-1"),
			Kind:       proto.String("purchase"),
			OccurTime:  occur,
			SessionId:  proto.String("550e8400-e29b-41d4-a716-446655440001"),
			CustomProperties: map[string]*commonv1.PropertyValue{
				"plan": commonv1.PropertyValue_builder{StringValue: proto.String(plan)}.Build(),
			},
		}.Build()
	}
	batch := func(projectID string, events ...*eventsv1.Event) []byte {
		data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(projectID), Events: events}.Build())
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		return data
	}

	errs := NewProcessor(ch.Conn).ProcessBatch(ctx, [][]byte{
		batch("proj-a", event(eventID(1), "free")),
		[]byte("not-proto"),
		batch("proj-b", event(eventID(2), "pro"), event(eventID(3), "team")),
	})

	if errs[0] != nil || errs[2] != nil || !natsworker.IsPermanentError(errs[1]) {
		t.Fatalf("errs = %v, want nil, permanent, nil", errs)
	}
	rows, err := ch.Conn.Query(ctx, `
SELECT project_id, event_id, variantElement(custom_properties['plan'], 'String')
FROM events ORDER BY event_id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got [][3]string
	for rows.Next() {
		var r [3]string
		if err := rows.Scan(&r[0], &r[1], &r[2]); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := [][3]string{
		{"proj-a", eventID(1), "free"},
		{"proj-b", eventID(2), "pro"},
		{"proj-b", eventID(3), "team"},
	}
	if len(got) != len(want) {
		t.Fatalf("stored %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stored %v, want %v", got, want)
		}
	}

	var parts uint64
	if err := ch.Conn.QueryRow(ctx, `
SELECT count() FROM system.parts
WHERE database = currentDatabase() AND table = 'events' AND active`).Scan(&parts); err != nil {
		t.Fatalf("count parts: %v", err)
	}
	if parts != 1 {
		t.Fatalf("events has %d parts, want the 1 a single insert writes", parts)
	}
}

// The insert is synchronous even where async inserts are on, as they are by default since
// ClickHouse 26: a failed async flush fails every insert that shared it.
func TestProcessBatch_InsertsSynchronously(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	ctx := t.Context()
	u, err := url.Parse(tc.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	// An async insert on this connection returns at once and flushes a minute later.
	q := u.Query()
	q.Set("async_insert", "1")
	q.Set("wait_for_async_insert", "0")
	q.Set("async_insert_use_adaptive_busy_timeout", "0")
	q.Set("async_insert_busy_timeout_max_ms", "60000")
	u.RawQuery = q.Encode()
	conn, err := chdep.NewWriterPool(ctx, &chdep.Config{URL: u.String()})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var async, wait bool
	if err := conn.QueryRow(ctx, "SELECT getSetting('async_insert'), getSetting('wait_for_async_insert')").Scan(&async, &wait); err != nil || !async || wait {
		t.Fatalf("async_insert %v, wait_for_async_insert %v, err %v; want async inserts that don't wait", async, wait, err)
	}

	if errs := NewProcessor(conn).ProcessBatch(ctx, [][]byte{message(t, "proj-a", eventID(1))}); errs[0] != nil {
		t.Fatalf("process: %v", errs[0])
	}
	var n uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM events").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("events holds %d rows right after the insert, want 1", n)
	}
}

// ClickHouse refuses an INSERT whose rows span more than 100 months, its default
// max_partitions_per_insert_block. The message holding them fails alone, retryable, and
// the messages fetched with it are stored.
func TestProcessBatch_StoresAroundAMessageClickHouseRefuses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	ctx := t.Context()
	event := func(id string, occur time.Time) *eventsv1.Event {
		return eventsv1.Event_builder{
			EventId:    proto.String(id),
			DistinctId: proto.String("user-1"),
			Kind:       proto.String("purchase"),
			OccurTime:  timestamppb.New(occur),
			SessionId:  proto.String("550e8400-e29b-41d4-a716-446655440001"),
		}.Build()
	}
	batch := func(projectID string, events ...*eventsv1.Event) []byte {
		data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(projectID), Events: events}.Build())
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		return data
	}
	var spread []*eventsv1.Event
	for i := range 101 {
		spread = append(spread, event(eventID(100+i), time.Date(2017, time.Month(1+i), 1, 12, 0, 0, 0, time.UTC)))
	}
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	errs := NewProcessor(tc.Conn).ProcessBatch(ctx, [][]byte{
		batch("proj-a", event(eventID(1), now)),
		batch("proj-b", spread...),
		batch("proj-c", event(eventID(2), now)),
	})

	if errs[0] != nil || errs[2] != nil {
		t.Fatalf("errs = %v, want nil for the messages ClickHouse accepts", errs)
	}
	if e, ok := errors.AsType[*clickhouse.Exception](errs[1]); !ok || e.Code != 252 || natsworker.IsPermanentError(errs[1]) {
		t.Fatalf("errs[1] = %v, want ClickHouse's retryable refusal of 101 partitions", errs[1])
	}
	rows, err := tc.Conn.Query(ctx, "SELECT project_id, count() FROM events GROUP BY project_id ORDER BY project_id")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	type stored struct {
		project string
		events  uint64
	}
	var got []stored
	for rows.Next() {
		var r stored
		if err := rows.Scan(&r.project, &r.events); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if want := []stored{{"proj-a", 1}, {"proj-c", 1}}; !slices.Equal(got, want) {
		t.Fatalf("stored %v, want %v", got, want)
	}
}
