package selfanalytics

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) {
	installTestMeterProvider()
	testutil.Main(m)
}

const (
	admin  = "ORG_ROLE_ADMIN"
	member = "ORG_ROLE_MEMBER"
)

// day is midnight on a day of December 2026.
func day(n int) time.Time { return time.Date(2026, time.December, n, 0, 0, 0, 0, time.UTC) }

type fixture struct {
	t       *testing.T
	pg      *pgxpool.Pool
	js      jetstream.JetStream
	project string // which gets the events
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and NATS")
	}
	f := &fixture{t: t, pg: testutil.SetupPostgres(t).PgW, js: testutil.SetupNATS(t).JetStream(t)}
	f.project = f.newProject(f.newOrg(day(1)), day(1))
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pg.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) newCustomer(email string, at time.Time) string {
	f.t.Helper()
	id := xid.New().String()
	f.exec("insert into customers (id, display_name, email, password_hash, picture_uri, create_time) values ($1, '', $2, '', '', $3)", id, email, at)
	return id
}

func (f *fixture) newOrg(at time.Time) string {
	f.t.Helper()
	id := xid.New().String()
	f.exec("insert into orgs (id, display_name, create_time) values ($1, 'Acme', $2)", id, at)
	return id
}

func (f *fixture) join(org, customer, role string, at time.Time) {
	f.t.Helper()
	f.exec("insert into org_members (org_id, customer_id, role, create_time) values ($1, $2, $3, $4)", org, customer, role, at)
}

func (f *fixture) newProject(org string, at time.Time) string {
	f.t.Helper()
	id := xid.New().String()
	f.exec("insert into projects (id, org_id, display_name, create_time) values ($1, $2, 'Web', $3)", id, org, at)
	return id
}

// queued returns the events in the queue, oldest first. Each has to be for the fixture's project.
func (f *fixture) queued() []*eventsv1.Event {
	f.t.Helper()
	stream, err := f.js.Stream(f.t.Context(), "events")
	if err != nil {
		f.t.Fatal(err)
	}
	consumer, err := stream.CreateConsumer(f.t.Context(), jetstream.ConsumerConfig{FilterSubject: natsdeps.EventsIngestSubject})
	if err != nil {
		f.t.Fatal(err)
	}
	messages, err := consumer.FetchNoWait(1000)
	if err != nil {
		f.t.Fatal(err)
	}
	var events []*eventsv1.Event
	for m := range messages.Messages() {
		var batch eventsv1.EventBatch
		if err := proto.Unmarshal(m.Data(), &batch); err != nil {
			f.t.Fatal(err)
		}
		if batch.GetProjectId() != f.project {
			f.t.Errorf("project %s got events, want only %s", batch.GetProjectId(), f.project)
		}
		events = append(events, batch.GetEvents()...)
	}
	if err := messages.Error(); err != nil {
		f.t.Fatal(err)
	}
	slices.SortStableFunc(events, func(a, b *eventsv1.Event) int {
		return a.GetOccurTime().AsTime().Compare(b.GetOccurTime().AsTime())
	})
	return events
}
