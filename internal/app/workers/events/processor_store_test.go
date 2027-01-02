package events

import (
	"context"
	"net/url"
	"slices"
	"testing"
	"time"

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

// An event is passive when its kind is, unless it says otherwise itself.
func TestProcessBatch_StoresWhatIsPassive(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	says := func(passive bool) map[string]*commonv1.PropertyValue {
		return map[string]*commonv1.PropertyValue{"$passive": commonv1.PropertyValue_builder{BoolValue: proto.Bool(passive)}.Build()}
	}
	batch := eventsv1.EventBatch_builder{ProjectId: proto.String("proj-a")}
	for i, e := range []eventsv1.Event_builder{
		{Kind: proto.String("page_view")},
		{Kind: proto.String("notification_received")},
		{Kind: proto.String("payment_failed"), AutoProperties: says(false)},
		{Kind: proto.String("order_shipped"), AutoProperties: says(true)},
	} {
		e.EventId, e.DistinctId = proto.String(eventID(i)), proto.String("user-1")
		e.OccurTime = timestamppb.New(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC))
		e.SessionId = proto.String("550e8400-e29b-41d4-a716-446655440001")
		batch.Events = append(batch.Events, e.Build())
	}
	data, err := proto.Marshal(batch.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if errs := NewProcessor(ch.Conn).ProcessBatch(t.Context(), [][]byte{data}); errs[0] != nil {
		t.Fatalf("ProcessBatch: %v", errs[0])
	}

	var passive []string
	if err := ch.Conn.QueryRow(t.Context(), "SELECT arraySort(groupArray(toString(kind))) FROM events WHERE passive").Scan(&passive); err != nil {
		t.Fatalf("read what is passive: %v", err)
	}
	if want := []string{"notification_received", "order_shipped"}; !slices.Equal(passive, want) {
		t.Errorf("passive: %q, want %q", passive, want)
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

// ClickHouse gives up on an insert soon after the worker does. It would store the batch beside its retry, and the rollups would count
// both.
func TestProcessBatch_InsertHasATimeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	conn := testutil.SetupClickHouse(t).Conn
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if errs := NewProcessor(conn).ProcessBatch(ctx, [][]byte{message(t, "proj-a", eventID(1))}); errs[0] != nil {
		t.Fatalf("process: %v", errs[0])
	}
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var limit uint64
	if err := conn.QueryRow(ctx, `SELECT max(toUInt64OrZero(Settings['max_execution_time'])) FROM system.query_log
		WHERE type = 'QueryFinish' AND query_kind = 'Insert' AND current_database = currentDatabase()`).Scan(&limit); err != nil || limit < 20 || limit > 25 {
		t.Errorf("ClickHouse gave the insert %d seconds (err %v), want 20 to 25", limit, err)
	}
}
