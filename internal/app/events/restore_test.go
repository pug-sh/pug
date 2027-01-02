package events

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/dlq"
	eventsworker "github.com/pug-sh/pug/internal/app/workers/events"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	project = "d5k2n8a60mo1c7q9t4vg"
	secret  = "a-value-no-operator-may-see"
)

// stack is what the commands run against: NATS, ClickHouse and Postgres, with one project.
type stack struct {
	client *natsworker.NATSClient
	js     jetstream.JetStream
	db     *clickhouse.Conn
	pg     *pgxpool.Pool
}

func newStack(t *testing.T) *stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tn, tc, tp := testutil.SetupNATS(t), testutil.SetupClickHouse(t), testutil.SetupPostgres(t)
	t.Setenv("NATS_URL", strings.Replace(tn.URL, "://", "://"+secret+"@", 1))
	t.Setenv("CLICKHOUSE_URL", tc.URL)
	t.Setenv("DATABASE_URL", tp.PgW.Config().ConnString())
	t.Setenv(natsworker.HealthAddrEnv, "off")
	client, err := natsworker.New(t.Context())
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(client.Close)
	s := &stack{client: client, js: client.GetJetStream(), db: tc.Conn, pg: tp.PgW}
	org := xid.New().String()
	s.sql(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.sql(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", project, org)
	return s
}

func (s *stack) sql(t *testing.T, stmt string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), stmt, args...); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// work runs the events worker, which here gives up on a batch after two tries.
func (s *stack) work(t *testing.T) {
	t.Helper()
	processor := eventsworker.NewProcessor(s.db)
	worker, err := natsworker.NewBatchWorker(natsworker.WorkerConfig{
		StreamName:        natsworker.EventsStream,
		ConsumerName:      natsworker.EventsConsumer,
		DurableName:       natsworker.EventsConsumer,
		DLQSubject:        natsworker.DLQEventsSubject,
		Concurrency:       4,
		MaxDeliver:        2,
		ProcessingTimeout: 20 * time.Second,
		AckWait:           30 * time.Second,
		BatchSize:         10,
		BatchBytes:        4 << 20,
		BatchWait:         50 * time.Millisecond,
		BackOff:           []time.Duration{10 * time.Millisecond},
	}, func(ctx context.Context, msgs []jetstream.Msg) []error {
		data := make([][]byte, len(msgs))
		for i, msg := range msgs {
			data[i] = msg.Data()
		}
		return processor.ProcessBatch(ctx, data)
	}, s.client)
	if err != nil {
		t.Fatalf("NewBatchWorker: %v", err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Start(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("worker: %v", err)
		}
	})
}

// refuse makes ClickHouse refuse every insert, as a server newer than its schema would.
func (s *stack) refuse(t *testing.T) { s.rename(t, "bot_reason", "bot_reason_of_tomorrow") }
func (s *stack) accept(t *testing.T) { s.rename(t, "bot_reason_of_tomorrow", "bot_reason") }

func (s *stack) rename(t *testing.T, from, to string) {
	t.Helper()
	if err := s.db.Exec(t.Context(), fmt.Sprintf("alter table events rename column %s to %s", from, to)); err != nil {
		t.Fatalf("rename a column: %v", err)
	}
}

func newEvent() *eventsv1.Event {
	return eventsv1.Event_builder{
		EventId:    proto.String(uuid.NewString()),
		DistinctId: proto.String("person-1"),
		SessionId:  proto.String(uuid.NewString()),
		Kind:       proto.String("signup"),
		OccurTime:  timestamppb.New(time.Now().Add(-time.Hour)),
		CustomProperties: map[string]*commonv1.PropertyValue{
			"plan": commonv1.PropertyValue_builder{StringValue: proto.String(secret)}.Build(),
		},
	}.Build()
}

func newEvents(n int) []*eventsv1.Event {
	events := make([]*eventsv1.Event, n)
	for i := range events {
		events[i] = newEvent()
	}
	return events
}

func of(person string) *eventsv1.Event {
	e := newEvent()
	e.SetDistinctId(person)
	return e
}

// publish puts a batch in the events stream, with no check of its events, and returns its number.
func (s *stack) publish(t *testing.T, projectID string, events ...*eventsv1.Event) uint64 {
	t.Helper()
	data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: &projectID, Events: events}.Build())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ack, err := s.js.Publish(t.Context(), natsworker.EventsIngestSubject, data, jetstream.WithMsgID(xid.New().String()))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return ack.Sequence
}

// settle waits until the worker is done with every batch.
func (s *stack) settle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		cons, err := s.js.Consumer(t.Context(), natsworker.EventsStream, natsworker.EventsConsumer)
		if err != nil {
			t.Fatalf("consumer: %v", err)
		}
		if cons.CachedInfo().AckFloor.Stream == s.last(t, natsworker.EventsStream) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker isn't done after 20s")
		}
	}
}

func (s *stack) state(t *testing.T, stream string) jetstream.StreamState {
	t.Helper()
	str, err := s.js.Stream(t.Context(), stream)
	if err != nil {
		t.Fatalf("stream %s: %v", stream, err)
	}
	return str.CachedInfo().State
}

func (s *stack) last(t *testing.T, stream string) uint64 { return s.state(t, stream).LastSeq }

// wantDLQ checks how many batches the DLQ holds.
func (s *stack) wantDLQ(t *testing.T, want uint64) {
	t.Helper()
	if got := s.state(t, natsworker.DLQEventsStream).Msgs; got != want {
		t.Errorf("the DLQ holds %d batches, want %d", got, want)
	}
}

// wantStored checks how many events ClickHouse has, and that the charts count each once.
func (s *stack) wantStored(t *testing.T, want uint64) {
	t.Helper()
	var stored, counted uint64
	for n, q := range map[*uint64]*chq.Query{
		&stored: chq.NewQuery().Select("uniqExact(event_id)").From("events").Where(chq.Eq("project_id", project)),
		&counted: chq.NewQuery().Select("sum(cnt)").From("dashboard_event_rollup_daily").
			Where(chq.Eq("project_id", project), chq.Eq("dim_name", "$__total__")),
	} {
		query, args, err := q.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if err := s.db.QueryRow(t.Context(), query, args...).Scan(n); err != nil {
			t.Fatalf("count: %v", err)
		}
	}
	if stored != want || counted != want {
		t.Errorf("ClickHouse has %d events and the charts count %d, want %d of both", stored, counted, want)
	}
}

// cli runs one command as `pug events` does, on connections of its own, and returns what it printed.
func (s *stack) cli(t *testing.T, run func(ctx context.Context, c *CLI, out *bytes.Buffer) error) (string, error) {
	t.Helper()
	c, err := New(t.Context())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	c.Patience = 20 * time.Second
	var out bytes.Buffer
	err = run(t.Context(), c, &out)
	if text := fmt.Sprint(out.String(), err); strings.Contains(text, secret) || strings.Contains(text, "person-") {
		t.Errorf("the output names a person, a property's value or the token of NATS:\n%s", text)
	}
	return anonymous(out.String()), err
}

func (s *stack) failed(t *testing.T) string {
	t.Helper()
	out, err := s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error { return c.Failed(ctx, out) })
	if err != nil {
		t.Fatalf("Failed: %v", err)
	}
	return out
}

func (s *stack) restore(t *testing.T, opts RestoreOptions) (string, error) {
	t.Helper()
	return s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error { return c.Restore(ctx, out, opts) })
}

// mustRestore runs a restore that has to succeed.
func (s *stack) mustRestore(t *testing.T, opts RestoreOptions) string {
	t.Helper()
	out, err := s.restore(t, opts)
	if err != nil {
		t.Fatalf("Restore: %v\n%s", err, out)
	}
	return out
}

// anonymous takes out what differs from run to run, and the padding at the end of a line.
func anonymous(out string) string {
	for _, r := range []struct{ was, is string }{
		{`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d`, "2026-12-30 10:03:09"},
		{`\d{4}-\d\d-\d\d\.`, "2027-01-29."},
		{`before \d\d:\d\d:\d\d UTC`, "before 10:03:09 UTC"},
		{`in table \S+ \(\S+\)`, "in table events"},
		{` at \S+?:\d+`, " at some-host:1234"},
		{`:1234/\w+`, ":1234/pug"},
		{`(?m) +$`, ""},
	} {
		out = regexp.MustCompile(r.was).ReplaceAllString(out, r.is)
	}
	return out
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}

func contains(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Errorf("no %q in:\n%s", part, out)
		}
	}
}

func TestRestore_BringsBackWhatTheWorkerGaveUpOn(t *testing.T) {
	s := newStack(t)
	s.work(t)
	want(t, "failed, with none", s.failed(t), "Using NATS at some-host:1234.\n\nThe DLQ is empty.\n")

	s.refuse(t)
	events := newEvents(10)
	pub := coreevents.NewPublisher(s.js)
	if _, err := pub.Publish(t.Context(), project, events); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	s.settle(t)
	again, err := pub.Publish(t.Context(), project, events)
	if err != nil || !again.Duplicate {
		t.Fatalf("a repeat within 2 minutes got %+v, %v, want it dropped", again, err)
	}
	s.accept(t)

	want(t, "failed", s.failed(t), `Using NATS at some-host:1234.

Batch  Failed (UTC)         Project               Events  Tries  Reason
1      2026-12-30 10:03:09  d5k2n8a60mo1c7q9t4vg  10      2      code: 16, message: No such column bot_reason in table events

1 batch, 10 events. The first one expires on 2027-01-29.
`)

	dryRun := RestoreOptions{DryRun: true}
	want(t, "dry run", s.mustRestore(t, dryRun), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
Dry run: nothing is sent or removed.
The worker is done with everything accepted before 10:03:09 UTC.

Batch  Project               Events  To store  Stored already  Left out  Can't store  Why
1      d5k2n8a60mo1c7q9t4vg  10      10        0               0         0

1 batch, 10 events: 10 to store, 0 stored already, 0 left out, 0 can't be stored.
`)
	s.wantDLQ(t, 1)
	s.wantStored(t, 0)

	want(t, "restore", s.mustRestore(t, RestoreOptions{}), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
The worker is done with everything accepted before 10:03:09 UTC.

Batch  Project               Events  To store  Stored already  Left out  Can't store  Why
1      d5k2n8a60mo1c7q9t4vg  10      10        0               0         0

1 batch, 10 events: 10 to store, 0 stored already, 0 left out, 0 can't be stored.

10 events sent to the worker, and found in ClickHouse afterwards.
1 batch removed from the DLQ.
`)
	s.wantDLQ(t, 0)
	s.wantStored(t, 10)

	want(t, "restore, with none", s.mustRestore(t, RestoreOptions{}), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
The worker is done with everything accepted before 10:03:09 UTC.

The DLQ is empty.
`)
	// The batch as it was accepted, and the one the restore sent.
	want(t, "dry run since an hour ago", s.mustRestore(t, RestoreOptions{Since: time.Now().Add(-time.Hour), DryRun: true}),
		`Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
Dry run: nothing is sent or removed.
The worker is done with everything accepted before 10:03:09 UTC.

2 batches, 20 events: 0 to store, 20 stored already, 0 left out, 0 can't be stored.
An event counts once for each batch it is in, including retries and restores.
This looks only for missing events. `+"`pug clickhouse repair-rollups`"+` lists where charts count wrong.
`)
}

func TestFailedBatch(t *testing.T) {
	s := newStack(t)
	s.work(t)
	good, bad := newEvent(), newEvent()
	when := time.Date(2026, 12, 30, 9, 58, 7, 120e6, time.UTC)
	good.SetOccurTime(timestamppb.New(when))
	bad.SetOccurTime(timestamppb.New(when))
	bad.SetSessionId("s-1")
	stored, failed := s.publish(t, project, good), s.publish(t, project, good, bad)
	s.settle(t)

	describe := func(n uint64) (string, error) {
		return s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error { return c.FailedBatch(ctx, out, n) })
	}
	out, err := describe(failed)
	if err != nil {
		t.Fatalf("FailedBatch: %v", err)
	}
	want(t, "a failed batch", out, fmt.Sprintf(`Using NATS at some-host:1234.

Batch     2
Project   d5k2n8a60mo1c7q9t4vg
Accepted  2026-12-30 10:03:09 UTC
Failed    2026-12-30 10:03:09 UTC
Tries     1
Reason    events[1].session_id: must be a valid UUID

Event                                 Name    Time (UTC)
%s  signup  2026-12-30 10:03:09.120
%s  signup  2026-12-30 10:03:09.120
`, good.GetEventId(), bad.GetEventId()))

	if out, err = describe(stored); err != nil {
		t.Fatalf("FailedBatch: %v", err)
	}
	contains(t, out, "Failed    it isn't in the DLQ\n", good.GetEventId())
	if _, err = describe(3); err == nil || !strings.Contains(err.Error(), "NATS has no batch 3") {
		t.Errorf("err = %v, want one saying that there is no batch 3", err)
	}
}

// A customer's code can send a batch again later than NATS remembers it. That copy is stored
// while the first one is still in the DLQ.
func TestRestore_SendsOnlyWhatIsMissing(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	whole, partly := newEvents(10), newEvents(10)
	s.publish(t, project, whole...)
	s.publish(t, project, partly...)
	s.settle(t)
	s.accept(t)
	s.publish(t, project, whole...)
	s.publish(t, project, partly[:4]...)
	s.settle(t)
	s.wantDLQ(t, 2)
	s.wantStored(t, 14)

	out := s.mustRestore(t, RestoreOptions{})
	contains(t, out,
		"1      d5k2n8a60mo1c7q9t4vg  10      0         10              0         0\n",
		"2      d5k2n8a60mo1c7q9t4vg  10      6         4               0         0\n",
		"\n6 events sent to the worker, and found in ClickHouse afterwards.\n2 batches removed from the DLQ.\n")
	if n := s.last(t, natsworker.EventsStream); n != 5 {
		t.Errorf("the restore sent %d batches, want 1", n-4)
	}
	s.wantDLQ(t, 0)
	s.wantStored(t, 20)
}

func TestRestore_StopsWhileTheCauseIsThere(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	for range 12 {
		s.publish(t, project, newEvents(2)...)
	}
	s.settle(t)
	s.wantDLQ(t, 12)

	out, err := s.restore(t, RestoreOptions{})
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, `
The worker gave up on 10 batches again, in the DLQ as 13, 14, 15, 16, 17, 18, 19, 20, 21, 22 now:
  code: 16, message: No such column bot_reason in table events
The other 2 were not sent. Fix the cause, then run this again.
`)
	if n := s.last(t, natsworker.EventsStream); n != 22 {
		t.Errorf("the restore sent %d batches, want 10", n-12)
	}
	s.wantDLQ(t, 12)
	s.wantStored(t, 0)

	s.accept(t)
	contains(t, s.mustRestore(t, RestoreOptions{}), "\n24 events sent to the worker, and found in ClickHouse afterwards.\n12 batches removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantStored(t, 24)
}

// A batch that found the DLQ full is only in the events stream.
func TestRestore_BringsBackWhatTheDLQHadNoRoomFor(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	s.publish(t, project, newEvents(2)...)
	s.settle(t)
	dlq, err := s.js.Stream(t.Context(), natsworker.DLQEventsStream)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	full := dlq.CachedInfo().Config
	full.MaxBytes = int64(dlq.CachedInfo().State.Bytes)
	if _, err := s.js.UpdateStream(t.Context(), full); err != nil {
		t.Fatalf("shrink the DLQ: %v", err)
	}
	first, second := s.publish(t, project, newEvents(3)...), s.publish(t, project, newEvents(4)...)
	s.settle(t)
	s.wantDLQ(t, 1)
	const hint = "\nThe DLQ is full, so it may lack some failed batches. `pug events restore --since <time>` finds those too.\n"
	contains(t, s.failed(t), "\n1 batch, 2 events. The first one expires on 2027-01-29."+hint)

	out, err := s.restore(t, RestoreOptions{Batches: []uint64{first}})
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, "\n1 batch arrived neither in ClickHouse nor in the DLQ: 4.\n", "the DLQ is full", "\nFix the cause, then run this again.\n")
	s.accept(t)
	contains(t, s.mustRestore(t, RestoreOptions{}), " 0 can't be stored."+hint, "\n1 batch removed from the DLQ.\n")
	contains(t, s.mustRestore(t, RestoreOptions{Batches: []uint64{second, second}}),
		"\n1 batch, 4 events: 4 to store, 0 stored already, 0 left out, 0 can't be stored.\n",
		"\n4 events sent to the worker, and found in ClickHouse afterwards.\n")
	s.wantStored(t, 6)

	contains(t, s.mustRestore(t, RestoreOptions{Since: time.Now().Add(-time.Minute)}),
		"3 events sent to the worker, and found in ClickHouse afterwards.\n")
	s.wantStored(t, 9)
}

func TestRestore_LeavesOut(t *testing.T) {
	s := newStack(t)
	s.work(t)
	gone, purged, foreign := xid.New().String(), xid.New().String(), xid.New().String()
	s.sql(t, "insert into projects (id, org_id, display_name) select $1, org_id, 'Gone' from projects where id = $2", gone, project)
	for _, id := range []string{gone, purged} {
		s.sql(t, "insert into project_deletions (project_id, requested_by, status) values ($1, 'ops', 'pending')", id)
	}
	erase := func(person, status string, completed any) {
		t.Helper()
		s.sql(t, `insert into compliance_requests (id, project_id, kind, external_id, distinct_ids, status, completed_at)
			values ($1, $2, 'erase', 'external id of ' || $3::text, array[$3::text], $4, $5)`, xid.New().String(), project, person, status, completed)
	}
	erase("person-who-came-back", "completed", time.Now().Add(-time.Hour))
	s.sql(t, `insert into compliance_requests (id, project_id, kind, external_id, status) values ($1, $2, 'erase', 'person-not-frozen', 'pending')`, xid.New().String(), project)

	s.refuse(t)
	s.publish(t, gone, newEvent())
	s.publish(t, purged, newEvent())
	unknown := s.publish(t, foreign, newEvent())
	s.publish(t, project, of("person-1"), of("person-erased-since"), of("person-being-erased"), of("person-not-frozen"),
		of("person-who-came-back"), of("person-kept"), of("person-that-Postgres-can't-hold-\x00"))
	s.settle(t)
	s.accept(t)
	erase("person-erased-since", "completed", time.Now())
	erase("person-being-erased", "processing", nil)
	erase("person-kept", "failed", nil)

	out, err := s.restore(t, RestoreOptions{})
	if err == nil {
		t.Errorf("a restore that left a batch in the DLQ succeeded:\n%s", out)
	}
	contains(t, out,
		"1      "+gone+"  1       0         0               1         0            project deleted\n",
		"2      "+purged+"  1       0         0               1         0            project deleted\n",
		"3      "+foreign+"  1       0         0               0         1            project not in Postgres\n",
		"4      "+project+"  7       4         0               3         0            person erased\n",
		fmt.Sprintf("\n4 events sent to the worker, and found in ClickHouse afterwards.\n"+
			"3 batches removed from the DLQ. 1 stays, since not all of its events can be stored: %d.\n", unknown))
	s.wantDLQ(t, 1)
	s.wantStored(t, 4)
}

// Without the batch as it was accepted, nothing says whether an erasure came before it or after.
func TestRestore_LeavesOutAnErasedPersonOfABatchFromAnUnknownTime(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.sql(t, `insert into compliance_requests (id, project_id, kind, external_id, distinct_ids, status, completed_at)
		values ($1, $2, 'erase', 'x', array['person-1'], 'completed', now() - interval '1 hour')`, xid.New().String(), project)
	s.refuse(t)
	s.publish(t, project, newEvent())
	s.settle(t)
	s.accept(t)
	contains(t, s.mustRestore(t, RestoreOptions{DryRun: true}), "1 batch, 1 event: 1 to store")

	// The number is another batch's if the events stream was made anew.
	other := nats.NewMsg(natsworker.DLQEventsSubject)
	other.Header.Set("stream_sequence", "1")
	other.Header.Set(jetstream.MsgIDHeader, "of a stream that is gone")
	var err error
	if other.Data, err = proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(project), Events: newEvents(1)}.Build()); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := s.js.PublishMsg(t.Context(), other); err != nil {
		t.Fatalf("publish: %v", err)
	}
	contains(t, s.mustRestore(t, RestoreOptions{DryRun: true}), "2 batches, 2 events: 1 to store, 0 stored already, 1 left out")

	accepted, err := s.js.Stream(t.Context(), natsworker.EventsStream)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if err := accepted.Purge(t.Context()); err != nil {
		t.Fatalf("purge: %v", err)
	}
	contains(t, s.mustRestore(t, RestoreOptions{}), "person erased\n", "\n2 batches removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantStored(t, 0)
}

func TestRestore_LooksAtTheBatchesOfATime(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.publish(t, project, newEvents(1)...)
	time.Sleep(10 * time.Millisecond)
	since := time.Now()
	s.publish(t, project, newEvents(2)...)
	time.Sleep(10 * time.Millisecond)
	until := time.Now()
	s.publish(t, project, newEvents(4)...)
	for want, opts := range map[string]RestoreOptions{
		"2 batches, 6 events: 0 to store, 6 stored already": {Since: since},
		"1 batch, 2 events: 0 to store, 2 stored already":   {Since: since, Until: until},
		"No batch was accepted in that time.\n":             {Since: time.Now().Add(time.Hour)},
	} {
		contains(t, s.mustRestore(t, opts), want)
	}
}

// Batches keep coming during a restore, and the worker may not be done with those.
func TestRestore_LooksAtNoneThatCameLater(t *testing.T) {
	s := newStack(t)
	const last = groupBatches + 1
	for range last + 1 {
		s.publish(t, project, newEvent())
	}
	_, err := s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error {
		r := &restore{CLI: c, Progress: dlq.NewProgress(out), Since: time.Now().Add(-time.Minute), last: last}
		var sizes []int
		var numbers []uint64
		err := r.inGroups(ctx, func(group []*batch) error {
			sizes = append(sizes, len(group))
			for _, b := range group {
				numbers = append(numbers, b.number)
			}
			return nil
		})
		if want := []int{groupBatches, 1}; !slices.Equal(sizes, want) {
			t.Errorf("groups of %v batches, want %v", sizes, want)
		}
		for i, n := range numbers {
			if n != uint64(i+1) {
				t.Fatalf("batch %d comes at place %d", n, i+1)
			}
		}

		r.Batches = []uint64{last + 1}
		if err := r.each(ctx, func(*batch) error { return nil }); err == nil {
			t.Errorf("batch %d was looked at, and the worker may still have it", last+1)
		}
		return err
	})
	if err != nil {
		t.Errorf("inGroups: %v", err)
	}
}

func TestRestore_SendsTheOthersOfABrokenBatch(t *testing.T) {
	s := newStack(t)
	s.work(t)
	broken := newEvent()
	broken.SetSessionId("s-1")
	good := newEvents(2)
	number := s.publish(t, project, good[0], broken, good[1])
	s.settle(t)
	contains(t, s.failed(t), "  3       1      events[1].session_id: must be a valid UUID\n")

	for _, want := range []string{
		"\n2 events sent to the worker, and found in ClickHouse afterwards.\n0 batches removed from the DLQ. 1 stays, since not all of its events can be stored: 1.\n",
		"\n0 batches removed from the DLQ. 1 stays, since not all of its events can be stored: 1.\n",
	} {
		out, err := s.restore(t, RestoreOptions{Batches: []uint64{number}})
		if err == nil {
			t.Errorf("a restore that could not store an event succeeded:\n%s", out)
		}
		contains(t, out, "  session_id: must be a valid UUID\n", want)
		s.wantDLQ(t, 1)
		s.wantStored(t, 2)
	}
}

func TestRestore_SendsAnEventOfTwoBatchesOnce(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	events := newEvents(3)
	for _, batch := range [][]*eventsv1.Event{events, append(newEvents(1), events...), events[:1]} {
		s.publish(t, project, batch...)
		s.settle(t) // The DLQ has them in the order in which they failed.
	}
	s.accept(t)

	contains(t, s.mustRestore(t, RestoreOptions{}),
		"2      d5k2n8a60mo1c7q9t4vg  4       1         0               3         0            also in 1\n",
		"3      d5k2n8a60mo1c7q9t4vg  1       0         0               1         0            also in 1\n",
		"\n4 events sent to the worker, and found in ClickHouse afterwards.\n3 batches removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantStored(t, 4)
}

func TestRestore_WaitsForTheWorker(t *testing.T) {
	s := newStack(t)
	for range 3 {
		s.publish(t, project, newEvents(2)...)
	}
	out, err := s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error {
		c.Patience = 100 * time.Millisecond
		return c.Restore(ctx, out, RestoreOptions{Since: time.Now().Add(-time.Minute)})
	})
	if err == nil || !strings.Contains(err.Error(), "finished no batch for 100ms, with 3 batches left") {
		t.Errorf("err = %v, want one saying that the worker stands still\n%s", err, out)
	}

	done := make(chan string)
	go func() {
		out, err := s.restore(t, RestoreOptions{Since: time.Now().Add(-time.Minute)})
		done <- fmt.Sprint(out, err)
	}()
	time.Sleep(300 * time.Millisecond)
	s.work(t)
	contains(t, <-done, "3 batches, 6 events: 0 to store, 6 stored already, 0 left out, 0 can't be stored.\n", "\n<nil>")
	s.wantStored(t, 6)
}

// stoppingDLQ stops the restore that is about to clear it.
type stoppingDLQ struct {
	jetstream.Stream
	stop context.CancelFunc
}

func (d stoppingDLQ) DeleteMsg(ctx context.Context, _ uint64) error {
	d.stop()
	return ctx.Err()
}

func TestRestore_CanBeStoppedAndRunAgain(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	s.publish(t, project, newEvents(5)...)
	s.settle(t)
	s.accept(t)

	out, err := s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		c.DLQ = stoppingDLQ{c.DLQ, func() {
			err := cron.WithLock(t.Context(), s.pg, cron.JobErasure, func(context.Context) error { return nil })
			if !errors.Is(err, cron.ErrLockHeld) {
				t.Errorf("an erasure pass during a restore: got %v, want %v", err, cron.ErrLockHeld)
			}
			stop()
		}}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if !errors.Is(err, dlq.ErrStopped) {
		t.Errorf("a stopped restore: got %v, want %v\n%s", err, dlq.ErrStopped, out)
	}
	if !strings.HasSuffix(out, "\n\n5 events sent to the worker, and found in ClickHouse afterwards.\n") {
		t.Errorf("a stopped restore doesn't end with what it did:\n%s", out)
	}
	s.wantDLQ(t, 1)
	s.wantStored(t, 5)

	contains(t, s.mustRestore(t, RestoreOptions{}), " 0 to store, 5 stored already,", "\n1 batch removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantStored(t, 5)
}

// With the DLQ full, only some of the batches that fail again are in it.
func TestSettle_KeepsWhatIsNowhereElse(t *testing.T) {
	in := func(place uint64, events ...*eventsv1.Event) *batch {
		return &batch{dlq: place, projectID: project, events: events, verdicts: make([]verdict, len(events))}
	}
	event := newEvent()
	arrived, refused, lost, partly, repeat := in(1, newEvent()), in(2, event), in(3, newEvent()), in(4, newEvents(2)...), in(5, event)
	arrived.verdicts[0].outcome = stored
	partly.verdicts[0].outcome, partly.verdicts[1].outcome = stored, cantStore

	got, done := settle([]*batch{arrived, refused, lost, partly, repeat}, []sending{
		{11, []item{{arrived, 0}}}, {12, []item{{refused, 0}}}, {13, []item{{lost, 0}}}, {14, []item{{partly, 0}}},
	}, map[uint64]dlq.Failure{12: {Reason: "refused"}})
	if want := []uint64{1, 2, 5}; !slices.Equal(done, want) {
		t.Errorf("%v leave the DLQ, want %v", done, want)
	}
	want := result{stored: 2, removed: 1, failed: []uint64{12}, reasons: []string{"refused"}, lost: []uint64{13}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("settle = %+v, want %+v", got, want)
	}
}

// expiringDLQ has lost every batch by the time the restore wants to send it.
type expiringDLQ struct{ jetstream.Stream }

func (expiringDLQ) GetMsg(context.Context, uint64, ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	return nil, jetstream.ErrMsgNotFound
}

func TestRestore_SaysWhatExpired(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	s.publish(t, project, newEvents(5)...)
	s.settle(t)
	s.accept(t)

	out, err := s.cli(t, func(ctx context.Context, c *CLI, out *bytes.Buffer) error {
		c.DLQ = expiringDLQ{c.DLQ}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, " 5 to store,", "\nNATS dropped 1 batch during the restore, since it keeps each for 30 days: 1.\n")
	s.wantStored(t, 0)
}

func TestRestore_StopsWhenItLooksInAnotherClickHouse(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	for range 12 {
		s.publish(t, project, newEvent())
	}
	s.settle(t)
	s.accept(t)

	t.Setenv("CLICKHOUSE_URL", testutil.SetupClickHouse(t).URL)
	out, err := s.restore(t, RestoreOptions{})
	if err == nil {
		t.Errorf("a restore that found nothing it sent succeeded:\n%s", out)
	}
	contains(t, out, "\n10 batches arrived neither in ClickHouse nor in the DLQ: 13, ", "another ClickHouse", "\nThe other 2 were not sent. Fix the cause,")
	s.wantDLQ(t, 12)
	s.wantStored(t, 10)
}

func TestRestore_WaitsForAnErasurePass(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.refuse(t)
	s.publish(t, project, newEvent())
	s.settle(t)
	s.accept(t)

	done := make(chan string, 1)
	err := cron.WithLock(t.Context(), s.pg, cron.JobErasure, func(context.Context) error {
		contains(t, s.mustRestore(t, RestoreOptions{DryRun: true}), "1 to store")
		go func() {
			out, err := s.restore(t, RestoreOptions{})
			done <- fmt.Sprint(out, err)
		}()
		select {
		case out := <-done:
			t.Errorf("the restore did not wait:\n%s", out)
			done <- out
		case <-time.After(time.Second):
		}
		s.wantDLQ(t, 1)
		return nil
	})
	if err != nil {
		t.Fatalf("WithLock: %v", err)
	}
	contains(t, <-done, "Waiting for an erasure pass or another restore to end.\n", "\n1 batch removed from the DLQ.\n<nil>")
	s.wantStored(t, 1)
}

// ClickHouse wraps a time that is far off around, so what it stored has another minute.
func TestCompare_FindsEventsOfAnyTime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for name, setup := range map[string]func(*testing.T) *testutil.TestClickHouse{
		"UTC": testutil.SetupClickHouse, testutil.NonUTCServerTimeZone: testutil.SetupClickHouseIST,
	} {
		t.Run(name, func(t *testing.T) {
			ch := setup(t)
			c := &CLI{&dlq.Queue{ClickHouse: ch.Conn}}
			var events []*eventsv1.Event
			for _, year := range []int{1, 1899, 1969, 1970, 2026, 2107, 2262, 2299, 2500, 9999} {
				e := newEvent()
				e.SetOccurTime(timestamppb.New(time.Date(year, 3, 1, 23, 59, 59, 999e6, time.UTC)))
				events = append(events, e)
			}
			data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(project), Events: events}.Build())
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(eventsworker.NewProcessor(ch.Conn).ProcessBatch(t.Context(), [][]byte{data})...); err != nil {
				t.Fatalf("store: %v", err)
			}

			// The same events as another project's, or with another name, id or minute, are others.
			var others []*eventsv1.Event
			for _, change := range []func(*eventsv1.Event){
				func(e *eventsv1.Event) { e.SetKind("login") },
				func(e *eventsv1.Event) { e.SetEventId(uuid.NewString()) },
				func(e *eventsv1.Event) { e.SetOccurTime(timestamppb.New(e.GetOccurTime().AsTime().Add(-time.Minute))) },
			} {
				e := proto.CloneOf(events[4])
				change(e)
				others = append(others, e)
			}
			batches := []*batch{
				{projectID: project, events: append(slices.Clone(events), others...)},
				{projectID: "another project", events: events},
			}
			var open []item
			for _, b := range batches {
				b.verdicts = make([]verdict, len(b.events))
				for i := range b.events {
					open = append(open, item{b, i})
				}
			}
			missing, err := c.judgeStored(t.Context(), slices.Clone(open))
			if err != nil {
				t.Fatalf("judgeStored: %v", err)
			}
			if !slices.Equal(missing, open[len(events):]) {
				t.Errorf("missing: %d events, want the %d others", len(missing), len(open)-len(events))
			}
		})
	}
}

// Two lookups for one project have the same text, by which ClickHouse's query cache goes.
func TestCompare_AsksClickHouseEachTime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	conn := testutil.SetupClickHouse(t).Conn
	kept := newEvent()
	data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(project), Events: []*eventsv1.Event{kept}}.Build())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(eventsworker.NewProcessor(conn).ProcessBatch(t.Context(), [][]byte{data})...); err != nil {
		t.Fatalf("store: %v", err)
	}

	c := &CLI{&dlq.Queue{ClickHouse: conn}}
	cached := ch.Context(t.Context(), ch.WithSettings(ch.Settings{"use_query_cache": 1}))
	for i, e := range []*eventsv1.Event{newEvent(), kept, newEvent()} {
		b := &batch{projectID: project, events: []*eventsv1.Event{e}, verdicts: make([]verdict, 1)}
		if _, err := c.judgeStored(cached, []item{{b, 0}}); err != nil {
			t.Fatalf("judgeStored: %v", err)
		}
		if got, want := b.verdicts[0].outcome == stored, e == kept; got != want {
			t.Errorf("lookup %d: stored = %t, want %t", i+1, got, want)
		}
	}
}
