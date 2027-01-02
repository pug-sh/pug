package profiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsworker "github.com/pug-sh/pug/internal/app/workers/events"
	aliasworker "github.com/pug-sh/pug/internal/app/workers/profiles/alias"
	identifyworker "github.com/pug-sh/pug/internal/app/workers/profiles/identify"
	upsertworker "github.com/pug-sh/pug/internal/app/workers/profiles/upsert"
	"github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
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
	people *coreprofiles.Service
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
	t.Setenv("NATS_CONSUMERS_CONFIG", oneTry(t))
	t.Setenv(natsworker.HealthAddrEnv, "off")
	client, err := natsworker.New(t.Context())
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(client.Close)
	s := &stack{client, client.GetJetStream(), tc.Conn, tp.PgW, coreprofiles.NewService(tp.PgW, tc.Conn)}
	org := xid.New().String()
	s.sql(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.sql(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", project, org)
	return s
}

// oneTry has the workers give up on a message at once, where five tries take a minute.
func oneTry(t *testing.T) string {
	t.Helper()
	consumers, err := os.ReadFile("../../../schema/nats/consumers.yaml")
	if err != nil {
		t.Fatalf("read the consumers: %v", err)
	}
	path := filepath.Join(t.TempDir(), "consumers.yaml")
	if err := os.WriteFile(path, bytes.ReplaceAll(consumers, []byte("max_deliver: 5"), []byte("max_deliver: 1")), 0o600); err != nil {
		t.Fatalf("write the consumers: %v", err)
	}
	return path
}

func (s *stack) sql(t *testing.T, stmt string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), stmt, args...); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// work runs these profile workers, or all three, until the test ends or the returned func is called.
func (s *stack) work(t *testing.T, names ...string) (stop func()) {
	t.Helper()
	start := map[string]func(context.Context) error{
		"identify": func(ctx context.Context) error { return identifyworker.StartWorker(ctx, s.pg, s.client) },
		"upsert":   func(ctx context.Context) error { return upsertworker.StartWorker(ctx, s.db, s.client) },
		"alias":    func(ctx context.Context) error { return aliasworker.StartWorker(ctx, s.db, s.client) },
	}
	if len(names) == 0 {
		names = []string{"identify", "upsert", "alias"}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Go(func() {
			if err := start[name](ctx); err != nil {
				t.Errorf("%s worker: %v", name, err)
			}
		})
	}
	stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	t.Cleanup(stop)
	return stop
}

// Each refuses whatever a worker wants to store, until the returned func is called.
func (s *stack) postgresRefuses(t *testing.T) (accept func()) {
	t.Helper()
	s.sql(t, "alter table profiles add constraint refused check (false) not valid")
	return func() { s.sql(t, "alter table profiles drop constraint refused") }
}

func (s *stack) clickhouseRefuses(t *testing.T, table string) (accept func()) {
	t.Helper()
	rename := func(from, to string) {
		if err := s.db.Exec(t.Context(), fmt.Sprintf("alter table %s rename column %s to %s", table, from, to)); err != nil {
			t.Fatalf("rename a column: %v", err)
		}
	}
	rename("external_id", "external_id_of_tomorrow")
	return func() { rename("external_id_of_tomorrow", "external_id") }
}

// identity is what an app says about a person.
type identity struct {
	project, person, anonymous, device string
	traits                             map[string]any
}

func (i identity) marshal(t *testing.T) []byte {
	t.Helper()
	traits, err := structpb.NewStruct(i.traits)
	if err != nil {
		t.Fatalf("traits: %v", err)
	}
	if i.project == "" {
		i.project = project
	}
	data, err := proto.Marshal(sdkprofilesv1.ProfileIdentifyMessage_builder{
		ProjectId: &i.project, ExternalId: &i.person, AnonymousId: &i.anonymous, DeviceId: &i.device, Traits: traits,
	}.Build())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

// identify puts a message in the profiles stream, as the API does, and returns its number.
func (s *stack) identify(t *testing.T, i identity) uint64 {
	t.Helper()
	return s.publish(t, natsworker.ProfileIdentifySubject, i.marshal(t), nil)
}

func (s *stack) publish(t *testing.T, subject string, data []byte, header nats.Header) uint64 {
	t.Helper()
	ack, err := s.js.PublishMsg(t.Context(), &nats.Msg{Subject: subject, Data: data, Header: header})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return ack.Sequence
}

// settle waits until the workers are done with every message.
func (s *stack) settle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for _, w := range workers {
		for {
			cons, err := s.js.Consumer(t.Context(), natsworker.ProfilesStream, w.Consumer)
			if err != nil {
				t.Fatalf("consumer: %v", err)
			}
			if info := cons.CachedInfo(); info.NumPending == 0 && info.NumAckPending == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the %s worker isn't done after 20s", w.Name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func (s *stack) stream(t *testing.T, name string) jetstream.Stream {
	t.Helper()
	stream, err := s.js.Stream(t.Context(), name)
	if err != nil {
		t.Fatalf("stream %s: %v", name, err)
	}
	return stream
}

func (s *stack) last(t *testing.T) uint64 {
	t.Helper()
	return s.stream(t, natsworker.ProfilesStream).CachedInfo().State.LastSeq
}

// wantDLQ checks how many messages the DLQ holds.
func (s *stack) wantDLQ(t *testing.T, want uint64) {
	t.Helper()
	if got := s.stream(t, natsworker.DLQProfilesStream).CachedInfo().State.Msgs; got != want {
		t.Errorf("the DLQ holds %d messages, want %d", got, want)
	}
}

// wantPerson checks that Postgres and the app both have a person with exactly these traits.
func (s *stack) wantPerson(t *testing.T, person string, want map[string]any) {
	t.Helper()
	row, err := dbread.New(s.pg).GetProfileByProjectAndExternalID(t.Context(), dbread.GetProfileByProjectAndExternalIDParams{ProjectID: project, ExternalID: person})
	if err != nil {
		t.Errorf("%s in Postgres: %v", person, err)
		return
	}
	shown, err := s.people.GetByExternalID(t.Context(), project, person, false)
	if err != nil {
		t.Errorf("%s in the app: %v", person, err)
		return
	}
	if !reflect.DeepEqual(row.Properties, want) {
		t.Errorf("%s in Postgres is %v, want %v", person, row.Properties, want)
	}
	want = maps.Clone(want)
	maps.DeleteFunc(want, func(_ string, v any) bool { return v == nil }) // ClickHouse's JSON keeps no null.
	if !reflect.DeepEqual(shown.Properties, want) || shown.ID != row.ID || !shown.UpdateTime.Equal(row.UpdateTime.Time.Truncate(time.Millisecond)) {
		t.Errorf("%s in the app is %+v, want %v and otherwise %+v", person, shown, want, row)
	}
}

func (s *stack) wantNobody(t *testing.T, person string) {
	t.Helper()
	row, err := dbread.New(s.pg).GetProfileByProjectAndExternalID(t.Context(), dbread.GetProfileByProjectAndExternalIDParams{ProjectID: project, ExternalID: person})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("%s in Postgres: %+v, %v, want nobody", person, row, err)
	}
	if shown, err := s.people.GetByExternalID(t.Context(), project, person, false); !errors.Is(err, coreprofiles.ErrProfileNotFound) {
		t.Errorf("%s in the app: %+v, %v, want nobody", person, shown, err)
	}
}

// wantOwner checks whose page the app opens for an anonymous id, or that it opens none.
func (s *stack) wantOwner(t *testing.T, anonymous, person string) {
	t.Helper()
	shown, err := s.people.GetByID(t.Context(), project, anonymous, false)
	if err != nil && (person != "" || !errors.Is(err, coreprofiles.ErrProfileNotFound)) {
		t.Errorf("whose %s is: %v", anonymous, err)
	}
	if shown.ExternalID != person {
		t.Errorf("%s is %q, want %q", anonymous, shown.ExternalID, person)
	}
}

// subscribe gives a device to a person, or to nobody yet, as a push subscription does.
func (s *stack) subscribe(t *testing.T, device, person string) {
	t.Helper()
	s.sql(t, `insert into profile_devices (id, project_id, platform, profile_id)
		values ($1, $2, 'ios', (select id from profiles where project_id = $2 and external_id = $3))
		on conflict (project_id, id) do update set profile_id = excluded.profile_id`, device, project, person)
}

func (s *stack) wantDevice(t *testing.T, device, person string) {
	t.Helper()
	var got string
	if err := s.pg.QueryRow(t.Context(), `select coalesce(p.external_id, '') from profile_devices d left join profiles p on p.id = d.profile_id
		where d.project_id = $1 and d.id = $2`, project, device).Scan(&got); err != nil {
		t.Fatalf("whose %s is: %v", device, err)
	}
	if got != person {
		t.Errorf("%s is %q, want %q", device, got, person)
	}
}

func (s *stack) event(t *testing.T, who, kind string, ago time.Duration) {
	t.Helper()
	data, err := proto.Marshal(eventsv1.EventBatch_builder{ProjectId: proto.String(project), Events: []*eventsv1.Event{eventsv1.Event_builder{
		EventId:    proto.String(uuid.NewString()),
		DistinctId: &who,
		SessionId:  proto.String(uuid.NewString()),
		Kind:       &kind,
		OccurTime:  timestamppb.New(time.Now().Add(-ago)),
	}.Build()}}.Build())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := errors.Join(eventsworker.NewProcessor(s.db).ProcessBatch(t.Context(), [][]byte{data})...); err != nil {
		t.Fatalf("store an event: %v", err)
	}
}

// funnel counts the people who did the first thing, and of those who then did the second.
func (s *stack) funnel(t *testing.T, first, second string) []float64 {
	t.Helper()
	step := func(kind string) *insightsv1.EventQuery {
		return insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: &kind}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()
	}
	now := time.Now()
	q, err := insights.BuildFunnelCountsQuery(insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
			Events:      []*insightsv1.EventQuery{step(first), step(second)},
		}.Build(),
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-24 * time.Hour)), To: timestamppb.New(now)}.Build(),
	}.Build(), project, now)
	if err != nil {
		t.Fatalf("funnel: %v", err)
	}
	rows, err := insights.NewExecutor(s.db).QueryFunnel(t.Context(), project, q)
	if err != nil {
		t.Fatalf("funnel: %v", err)
	}
	var counts []float64
	for _, row := range rows {
		counts = append(counts, row.Value)
	}
	return counts
}

// output is what a command printed. The first time it holds at, then runs.
type output struct {
	bytes.Buffer
	at   string
	then func()
}

func (o *output) Write(p []byte) (int, error) {
	n, err := o.Buffer.Write(p)
	if o.then != nil && strings.Contains(o.String(), o.at) {
		then := o.then
		o.then = nil
		then()
	}
	return n, err
}

// cli runs one command as `pug profiles` does, on connections of its own, and returns what it printed.
func (s *stack) cli(t *testing.T, out *output, run func(ctx context.Context, c *CLI, out io.Writer) error) (string, error) {
	t.Helper()
	c, err := New(t.Context())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	c.Patience = 20 * time.Second
	err = run(t.Context(), c, out)
	text := fmt.Sprint(out.String(), err)
	for _, hidden := range []string{secret, "person-", "anon-", "device-"} {
		if strings.Contains(text, hidden) {
			t.Errorf("the output has %q in it:\n%s", hidden, text)
		}
	}
	return steady(out.String()), err
}

func (s *stack) failed(t *testing.T) string {
	t.Helper()
	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error { return c.Failed(ctx, out) })
	if err != nil {
		t.Fatalf("Failed: %v", err)
	}
	return out
}

func (s *stack) failedMessage(t *testing.T, number uint64) (string, error) {
	t.Helper()
	return s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error { return c.FailedMessage(ctx, out, number) })
}

func (s *stack) restore(t *testing.T, messages ...uint64) (string, error) {
	t.Helper()
	return s.restoreTo(t, &output{}, messages...)
}

func (s *stack) restoreTo(t *testing.T, out *output, messages ...uint64) (string, error) {
	t.Helper()
	return s.cli(t, out, func(ctx context.Context, c *CLI, out io.Writer) error {
		return c.Restore(ctx, out, RestoreOptions{Messages: messages})
	})
}

func (s *stack) dryRun(t *testing.T, messages ...uint64) string {
	t.Helper()
	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		return c.Restore(ctx, out, RestoreOptions{Messages: messages, DryRun: true})
	})
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	return out
}

// mustRestore runs a restore that has to succeed.
func (s *stack) mustRestore(t *testing.T, messages ...uint64) string {
	t.Helper()
	out, err := s.restore(t, messages...)
	if err != nil {
		t.Fatalf("Restore: %v\n%s", err, out)
	}
	return out
}

// steady takes out what differs from run to run, and the padding at the end of a line.
func steady(out string) string {
	for _, r := range []struct{ was, is string }{
		{`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d`, "2027-01-02 10:03:09"},
		{`\d{4}-\d\d-\d\d\.`, "2027-02-01."},
		{`before \d\d:\d\d:\d\d UTC`, "before 10:03:09 UTC"},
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
