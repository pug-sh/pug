package events

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreevents "github.com/pug-sh/pug/internal/core/events"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

var storedAt = time.Date(2026, 12, 15, 10, 0, 10, 0, time.UTC)

// eventAt is an event with a text and a number property, so every view of events writes
// something for it, and with a person per kind, so a view keyed by person tells kinds
// apart.
func eventAt(id, kind string, at time.Time) *eventsv1.Event {
	return eventsv1.Event_builder{
		EventId:    proto.String(id),
		DistinctId: proto.String("user-" + kind),
		Kind:       proto.String(kind),
		OccurTime:  timestamppb.New(at),
		SessionId:  proto.String("550e8400-e29b-41d4-a716-446655440001"),
		CustomProperties: map[string]*commonv1.PropertyValue{
			"plan":   commonv1.PropertyValue_builder{StringValue: proto.String("pro")}.Build(),
			"amount": commonv1.PropertyValue_builder{IntValue: proto.Int64(7)}.Build(),
		},
	}.Build()
}

func msgOf(t *testing.T, projectID string, evs ...*eventsv1.Event) Message {
	t.Helper()
	data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(projectID), Events: evs}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return Message{Data: data}
}

func redelivered(m Message) Message {
	m.Redelivered = true
	return m
}

// mustProcess runs one call and fails on any message's error.
func mustProcess(t *testing.T, conn driver.Conn, msgs ...Message) {
	t.Helper()
	for i, err := range NewProcessor(conn).ProcessBatch(t.Context(), msgs) {
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
}

// keepEveryRow stops events from merging, so its row count is the number of rows inserted.
func keepEveryRow(t *testing.T, conn driver.Conn) {
	t.Helper()
	if err := conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
}

func rowsOf(t *testing.T, conn driver.Conn, id string) uint64 {
	t.Helper()
	var n uint64
	if err := conn.QueryRow(t.Context(), "SELECT count() FROM events WHERE event_id = ?", id).Scan(&n); err != nil {
		t.Fatalf("count rows of %s: %v", id, err)
	}
	return n
}

// viewCounts is how many times each view counted a project's events of one kind.
type viewCounts struct{ daily, halfHour, activity, names, propertyKeys, numeric uint64 }

func viewsOf(t *testing.T, conn driver.Conn, projectID, kind string) viewCounts {
	t.Helper()
	var c viewCounts
	for _, q := range []struct {
		query string
		dest  *uint64
	}{
		{"SELECT sum(cnt) FROM dashboard_event_rollup_daily WHERE project_id = ? AND kind = ? AND dim_name = '$__total__'", &c.daily},
		{"SELECT sum(cnt) FROM dashboard_event_rollup_30m WHERE project_id = ? AND kind = ? AND dim_name = '$__total__'", &c.halfHour},
		{"SELECT countMerge(total_events_state) FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = concat('user-', ?)", &c.activity},
		{"SELECT uniqExact(kind) FROM event_names WHERE project_id = ? AND kind = ?", &c.names},
		{"SELECT sum(event_count) FROM property_keys_event_monthly WHERE project_id = ? AND kind = ? AND key = 'plan'", &c.propertyKeys},
		{"SELECT sum(cnt) FROM dashboard_numeric_rollup_30m WHERE project_id = ? AND kind = ? AND property = 'amount'", &c.numeric},
	} {
		if err := conn.QueryRow(t.Context(), q.query, projectID, kind).Scan(q.dest); err != nil {
			t.Fatalf("%s: %v", q.query, err)
		}
	}
	return c
}

// An SDK that loses the answer to a send puts its events back and sends them again with
// newer ones, so a copy comes in a message that differs from the first one.
func TestProcessBatch_SkipsEventsAlreadyStored(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	stored := eventAt(eventID(1), "page_view", storedAt)
	mustProcess(t, ch.Conn, msgOf(t, "proj-a", stored))

	// The redelivered message is never looked up, so positions in the lookup aren't
	// positions in the call: one read against the wrong row skips a new event instead.
	mustProcess(t, ch.Conn,
		redelivered(msgOf(t, "proj-a", eventAt(eventID(2), "page_view", storedAt), eventAt(eventID(3), "page_view", storedAt))),
		msgOf(t, "proj-a", eventAt(eventID(4), "page_view", storedAt), stored, eventAt(eventID(5), "page_view", storedAt)),
		msgOf(t, "proj-b", eventAt(eventID(6), "page_view", storedAt)),
	)

	for n := 1; n <= 6; n++ {
		if got := rowsOf(t, ch.Conn, eventID(n)); got != 1 {
			t.Errorf("event %d has %d rows, want 1", n, got)
		}
	}
	if got, want := viewsOf(t, ch.Conn, "proj-a", "page_view"), (viewCounts{5, 5, 5, 1, 5, 5}); got != want {
		t.Errorf("proj-a's views counted %+v, want %+v", got, want)
	}
	if got, want := viewsOf(t, ch.Conn, "proj-b", "page_view"), (viewCounts{1, 1, 1, 1, 1, 1}); got != want {
		t.Errorf("proj-b's views counted %+v, want %+v", got, want)
	}
}

func TestProcessBatch_KeepsOneOfEachRepeatInACall(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	e := eventAt(eventID(1), "page_view", storedAt)
	upper := eventAt(strings.ToUpper(eventID(1)), "page_view", storedAt)
	mustProcess(t, ch.Conn, msgOf(t, "proj-a", e, e, upper), msgOf(t, "proj-a", e))
	mustProcess(t, ch.Conn, msgOf(t, "proj-a", upper))

	if got := rowsOf(t, ch.Conn, eventID(1)); got != 1 {
		t.Errorf("the event has %d rows, want 1", got)
	}
	if got, want := viewsOf(t, ch.Conn, "proj-a", "page_view"), (viewCounts{1, 1, 1, 1, 1, 1}); got != want {
		t.Errorf("the views counted %+v, want %+v", got, want)
	}
}

// Only a row events would replace is a copy: same project, kind and id in the same minute.
func TestProcessBatch_SkipsOnlyTheSameSortKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	id := eventID(1)
	mustProcess(t, ch.Conn, msgOf(t, "proj-a", eventAt(id, "page_view", storedAt)))
	mustProcess(t, ch.Conn,
		msgOf(t, "proj-a",
			eventAt(id, "click", storedAt),
			eventAt(id, "page_view", storedAt.Add(time.Minute)),
			eventAt(id, "page_view", storedAt.Add(24*time.Hour)),
			eventAt(id, "page_view", storedAt.Add(20*time.Second)), // same minute: a copy
		),
		msgOf(t, "proj-b", eventAt(id, "page_view", storedAt)),
	)

	var got []string
	rows, err := ch.Conn.Query(t.Context(), "SELECT project_id, kind, toString(occur_time) FROM events ORDER BY ALL")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p, k, at string
		if err := rows.Scan(&p, &k, &at); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, p+" "+k+" "+at)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := []string{
		"proj-a click 2026-12-15 10:00:10.000",
		"proj-a page_view 2026-12-15 10:00:10.000",
		"proj-a page_view 2026-12-15 10:01:10.000",
		"proj-a page_view 2026-12-16 10:00:10.000",
		"proj-b page_view 2026-12-15 10:00:10.000",
	}
	if !slices.Equal(got, want) {
		t.Errorf("events holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// breakViews makes every insert into events fail in a view until the returned func runs.
func breakViews(t *testing.T, conn driver.Conn) (fix func()) {
	t.Helper()
	for _, q := range []string{
		"CREATE TABLE broken_target (x UInt8) ENGINE = MergeTree ORDER BY x",
		"CREATE MATERIALIZED VIEW broken_mv TO broken_target AS SELECT toUInt8(throwIf(length(kind) > 0, 'broken view')) AS x FROM events",
	} {
		if err := conn.Exec(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return func() {
		t.Helper()
		if err := conn.Exec(t.Context(), "DROP VIEW broken_mv SYNC"); err != nil {
			t.Fatalf("drop the broken view: %v", err)
		}
	}
}

// half leaves msg's rows in events without every view having them, as an insert that
// fails in a view does.
func half(t *testing.T, conn driver.Conn, msg Message, id string) {
	t.Helper()
	fix := breakViews(t, conn)
	errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{msg})
	if errs[0] == nil || natsworker.IsPermanentError(errs[0]) {
		t.Fatalf("a view that throws gave %v, want a retryable error", errs[0])
	}
	fix()
	if got := rowsOf(t, conn, id); got != 1 {
		t.Fatalf("the failed insert left %d rows in events, want 1: ClickHouse no longer half-finishes it", got)
	}
}

// A view that threw leaves the rows in events and not in every view, and only the
// redelivery can fill those views, so it inserts its events again.
func TestProcessBatch_RedeliveryFillsTheViewsAFailedInsertMissed(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	msg := msgOf(t, "proj-a", eventAt(eventID(1), "page_view", storedAt))
	half(t, ch.Conn, msg, eventID(1))

	mustProcess(t, ch.Conn, redelivered(msg))

	if got := rowsOf(t, ch.Conn, eventID(1)); got != 2 {
		t.Errorf("the event has %d rows, want the failed attempt's and the redelivery's", got)
	}
	assertEveryViewHas(t, ch.Conn, "proj-a", "page_view")
}

// The redelivered message's event is stored by its own failed attempt, so the copy of it
// in an SDK's re-send, beside a newer event, is skipped as stored. Repeats are dropped
// after that, or the copy would stand in for the redelivered event and be skipped with it.
func TestProcessBatch_RedeliveryBesideItsCopyFillsTheViews(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	msg := msgOf(t, "proj-a", eventAt(eventID(1), "page_view", storedAt))
	half(t, ch.Conn, msg, eventID(1))

	mustProcess(t, ch.Conn,
		msgOf(t, "proj-a", eventAt(eventID(1), "page_view", storedAt), eventAt(eventID(2), "click", storedAt)),
		redelivered(msg),
	)

	if got := rowsOf(t, ch.Conn, eventID(1)); got != 2 {
		t.Errorf("the event has %d rows, want the failed attempt's and the redelivery's", got)
	}
	if got := rowsOf(t, ch.Conn, eventID(2)); got != 1 {
		t.Errorf("the re-send's new event has %d rows, want 1", got)
	}
	assertEveryViewHas(t, ch.Conn, "proj-a", "page_view")
	assertEveryViewHas(t, ch.Conn, "proj-a", "click")
}

func assertEveryViewHas(t *testing.T, conn driver.Conn, projectID, kind string) {
	t.Helper()
	got := viewsOf(t, conn, projectID, kind)
	for name, n := range map[string]uint64{
		"dashboard_event_rollup_daily": got.daily, "dashboard_event_rollup_30m": got.halfHour,
		"distinct_id_activity_states": got.activity, "event_names": got.names,
		"property_keys_event_monthly": got.propertyKeys, "dashboard_numeric_rollup_30m": got.numeric,
	} {
		if n == 0 {
			t.Errorf("%s never got the %s", name, kind)
		}
	}
}

// ClickHouse's query cache keys a query on its text and not on its external tables, so on
// a server that turns it on the lookup could get another batch's rows.
func TestProcessBatch_LookupIgnoresTheQueryCache(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	keepEveryRow(t, tc.Conn)
	a, b := eventAt(eventID(1), "page_view", storedAt), eventAt(eventID(2), "page_view", storedAt)
	x, y := eventAt(eventID(3), "page_view", storedAt), eventAt(eventID(4), "page_view", storedAt)
	mustProcess(t, tc.Conn, msgOf(t, "proj-a", a, b))

	u, err := url.Parse(tc.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	q := u.Query()
	q.Set("use_query_cache", "1")
	// getSetting below is a non-deterministic function, which the cache refuses by default.
	q.Set("query_cache_nondeterministic_function_handling", "ignore")
	u.RawQuery = q.Encode()
	conn, err := chdep.NewWriterPool(t.Context(), &chdep.Config{URL: u.String()})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var on bool
	if err := conn.QueryRow(t.Context(), "SELECT getSetting('use_query_cache')").Scan(&on); err != nil || !on {
		t.Fatalf("use_query_cache %v, err %v; want the cache on", on, err)
	}

	mustProcess(t, conn, msgOf(t, "proj-a", a, x)) // a is stored, at position 0
	mustProcess(t, conn, msgOf(t, "proj-a", y, b)) // b is stored, at position 1

	for n := 1; n <= 4; n++ {
		if got := rowsOf(t, tc.Conn, eventID(n)); got != 1 {
			t.Errorf("event %d has %d rows, want 1", n, got)
		}
	}
}

// The whole path, with the re-send an SDK makes: the events of a send whose answer it lost,
// cut into a new batch with a newer one.
func TestStartWorker_StoresAResentEventOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	keepEveryRow(t, ch.Conn)
	t.Setenv("NATS_URL", testutil.SetupNATS(t).URL)
	t.Setenv("NATS_CONSUMERS_CONFIG", "../../../../schema/nats/consumers.yaml")
	t.Setenv("NATS_STREAMS_CONFIG", "../../../../schema/nats/streams.yaml")
	client, err := natsworker.New(t.Context())
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(client.Close)

	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := StartWorker(ctx, ch.Conn, client); err != nil {
			t.Errorf("worker: %v", err)
		}
	})
	t.Cleanup(func() { stop(); wg.Wait() })

	pub := coreevents.NewPublisher(client.GetJetStream())
	publish := func(evs ...*eventsv1.Event) {
		t.Helper()
		if err := pub.Publish(t.Context(), "proj-a", evs); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	// settled waits until the worker has acknowledged every message in the stream, which it
	// does only once their insert has come back with every view filled.
	settled := func() {
		t.Helper()
		js := client.GetJetStream()
		stream, err := js.Stream(t.Context(), "events")
		if err != nil {
			t.Fatalf("events stream: %v", err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			si, err := stream.Info(t.Context())
			if err != nil {
				t.Fatalf("stream info: %v", err)
			}
			cons, err := js.Consumer(t.Context(), "events", "events-writer-durable")
			if err == nil {
				ci, err := cons.Info(t.Context())
				if err != nil {
					t.Fatalf("consumer info: %v", err)
				}
				if ci.NumPending == 0 && ci.NumAckPending == 0 && ci.AckFloor.Stream >= si.State.LastSeq {
					return
				}
			} else if !errors.Is(err, jetstream.ErrConsumerNotFound) { // the worker creates it
				t.Fatalf("consumer: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatal("the worker never settled every message")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	first, second := eventAt(eventID(1), "page_view", storedAt), eventAt(eventID(2), "page_view", storedAt)
	publish(first, second)
	settled()
	publish(first, second, eventAt(eventID(3), "page_view", storedAt))
	settled()

	for n := 1; n <= 3; n++ {
		if got := rowsOf(t, ch.Conn, eventID(n)); got != 1 {
			t.Errorf("event %d has %d rows, want 1", n, got)
		}
	}
	if got, want := viewsOf(t, ch.Conn, "proj-a", "page_view"), (viewCounts{3, 3, 3, 1, 3, 3}); got != want {
		t.Errorf("the views counted %+v, want %+v", got, want)
	}
}

// fakeStreamMsg is a jetstream.Msg with the parts the worker reads.
type fakeStreamMsg struct {
	jetstream.Msg
	data    []byte
	headers nats.Header
	meta    *jetstream.MsgMetadata
}

func (m *fakeStreamMsg) Data() []byte                              { return m.data }
func (m *fakeStreamMsg) Headers() nats.Header                      { return m.headers }
func (m *fakeStreamMsg) Metadata() (*jetstream.MsgMetadata, error) { return m.meta, nil }

func TestMessages_MarksRedeliveries(t *testing.T) {
	got := messages([]jetstream.Msg{
		&fakeStreamMsg{data: []byte("a"), meta: &jetstream.MsgMetadata{NumDelivered: 1}},
		&fakeStreamMsg{data: []byte("b"), meta: &jetstream.MsgMetadata{NumDelivered: 2}},
		&fakeStreamMsg{data: []byte("c"), headers: nats.Header{"original_stream": {"events"}}, meta: &jetstream.MsgMetadata{NumDelivered: 1}},
	})
	want := []Message{{[]byte("a"), false}, {[]byte("b"), true}, {[]byte("c"), true}}
	if len(got) != len(want) {
		t.Fatalf("got %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if string(got[i].Data) != string(want[i].Data) || got[i].Redelivered != want[i].Redelivered {
			t.Errorf("message %d = {%q, %v}, want {%q, %v}", i, got[i].Data, got[i].Redelivered, want[i].Data, want[i].Redelivered)
		}
	}
}

// foundRow is one row of a fake lookup's answer.
type foundRow struct {
	i  uint32
	id uuid.UUID
}

type fakeRows struct {
	driver.Rows
	rows []foundRow
	next int
}

func (r *fakeRows) Next() bool { r.next++; return r.next <= len(r.rows) }
func (r *fakeRows) Scan(dest ...any) error {
	*dest[0].(*uint32) = r.rows[r.next-1].i
	*dest[1].(*uuid.UUID) = r.rows[r.next-1].id
	return nil
}
func (r *fakeRows) Err() error   { return nil }
func (r *fakeRows) Close() error { return nil }

func mustUUID(t *testing.T, id string) uuid.UUID {
	t.Helper()
	u, err := uuid.Parse(id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// A lookup that fails, or answers for another batch, must not cost an event: the insert
// goes ahead with everything, and the failure is counted.
func TestProcessBatch_AFailedLookupInsertsEverything(t *testing.T) {
	old := lookupTimeout
	lookupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { lookupTimeout = old })
	for name, conn := range map[string]*fakeChConn{
		"error":         {lookupErr: errors.New("connection reset")},
		"stalled":       {lookupStalls: true},
		"another event": {found: []foundRow{{0, uuid.New()}}},
		"past the end":  {found: []foundRow{{2, mustUUID(t, eventID(1))}}},
	} {
		t.Run(name, func(t *testing.T) {
			before := counterValue(t, "events.stored_lookup_failed_total", "")
			errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{{Data: message(t, "proj-a", eventID(1), eventID(2))}})

			if errs[0] != nil {
				t.Fatalf("errs[0] = %v, want nil", errs[0])
			}
			if want := [][]string{{eventID(1), eventID(2)}}; !slices.EqualFunc(conn.sent, want, slices.Equal) {
				t.Errorf("sent %v, want %v", conn.sent, want)
			}
			if got := counterValue(t, "events.stored_lookup_failed_total", "") - before; got != 1 {
				t.Errorf("counted %d failed lookups, want 1", got)
			}
		})
	}
}

func TestProcessBatch_StoredEventsAreLeftOutAndCounted(t *testing.T) {
	conn := &fakeChConn{found: []foundRow{{1, mustUUID(t, eventID(2))}}}
	before := counterValue(t, "events.copies_skipped_total", "stored")
	if errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{{Data: message(t, "proj-a", eventID(1), eventID(2), eventID(3))}}); errs[0] != nil {
		t.Fatalf("errs[0] = %v, want nil", errs[0])
	}
	if want := [][]string{{eventID(1), eventID(3)}}; !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Errorf("sent %v, want %v", conn.sent, want)
	}
	if got := counterValue(t, "events.copies_skipped_total", "stored") - before; got != 1 {
		t.Errorf("counted %d stored copies, want 1", got)
	}
}

// Nothing to insert, so nothing that can fail: the messages are settled at once.
func TestProcessBatch_EveryEventStoredNeedsNoInsert(t *testing.T) {
	conn := &fakeChConn{found: []foundRow{{0, mustUUID(t, eventID(1))}, {1, mustUUID(t, eventID(2))}}}
	errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{
		{Data: message(t, "proj-a", eventID(1))},
		{Data: message(t, "proj-b", eventID(2))},
	})
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("errs = %v, want nil", errs)
	}
	if conn.prepared != 0 {
		t.Errorf("prepared %d batches, want none", conn.prepared)
	}
}

// An insert that fails redelivers its messages, and a redelivered message inserts every
// event it holds. One with nothing left to insert is settled, so it can't come back.
func TestProcessBatch_AFullyStoredMessageDoesNotShareTheInsertsFate(t *testing.T) {
	conn := &fakeChConn{found: []foundRow{{0, mustUUID(t, eventID(1))}}, sendErr: errors.New("connection reset")}
	errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{
		{Data: message(t, "proj-a", eventID(1))},
		{Data: message(t, "proj-b", eventID(2))},
	})
	if errs[0] != nil || errs[1] == nil {
		t.Fatalf("errs = %v, want the stored message settled and the other retried", errs)
	}
}

func TestProcessBatch_RedeliveriesAreNotLookedUp(t *testing.T) {
	conn := &fakeChConn{found: []foundRow{{0, mustUUID(t, eventID(1))}}}
	if errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{{Data: message(t, "proj-a", eventID(1)), Redelivered: true}}); errs[0] != nil {
		t.Fatalf("errs[0] = %v, want nil", errs[0])
	}
	if conn.lookups != 0 {
		t.Errorf("made %d lookups, want none", conn.lookups)
	}
	if want := [][]string{{eventID(1)}}; !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Errorf("sent %v, want %v", conn.sent, want)
	}
}

// Dropping the bad message rebuilds the insert, and the repeat it held is no repeat then.
func TestProcessBatch_ARepeatOutlivesTheBadMessageThatHeldItsTwin(t *testing.T) {
	twin := eventAt(eventID(1), "page_view", storedAt)
	conn := &fakeChConn{appendErr: map[string]error{eventID(2): errors.New("variant slot mismatch")}}
	before := counterValue(t, "events.copies_skipped_total", "repeated")
	errs := NewProcessor(conn).ProcessBatch(t.Context(), []Message{
		msgOf(t, "proj-a", twin),
		msgOf(t, "proj-a", twin, eventAt(eventID(2), "page_view", storedAt)),
	})
	if errs[0] != nil || !natsworker.IsPermanentError(errs[1]) {
		t.Fatalf("errs = %v, want nil, permanent", errs)
	}
	if want := [][]string{{eventID(1)}}; !slices.EqualFunc(conn.sent, want, slices.Equal) {
		t.Errorf("sent %v, want %v", conn.sent, want)
	}
	if got := counterValue(t, "events.copies_skipped_total", "repeated") - before; got != 0 {
		t.Errorf("counted %d repeats, want none: the twin went with the bad message", got)
	}
}

var (
	meterOnce   sync.Once
	meterReader *sdkmetric.ManualReader
)

// counterValue reads a counter's total for one reason, or for every series when reason is
// empty. The counters are process-wide, so tests compare two reads.
func counterValue(t *testing.T, name, reason string) int64 {
	t.Helper()
	meterOnce.Do(func() {
		meterReader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(meterReader)))
	})
	var rm metricdata.ResourceMetrics
	if err := meterReader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s has data type %T, want a sum", name, m.Data)
			}
			for _, dp := range sum.DataPoints {
				if v, _ := dp.Attributes.Value(attribute.Key("reason")); reason == "" || v.AsString() == reason {
					total += dp.Value
				}
			}
		}
	}
	return total
}
