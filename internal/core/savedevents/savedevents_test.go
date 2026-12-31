package savedevents

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/correlation"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// store is a Service over databases with two projects of one org.
type store struct {
	*Service
	pg             *pgxpool.Pool
	ch             driver.Conn
	project, other string
}

func newStore(t *testing.T) *store {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	s := &store{
		pg: testutil.SetupPostgres(t).PgW, ch: testutil.SetupClickHouse(t).Conn, project: xid.New().String(), other: xid.New().String(),
	}
	s.Service = NewService(s.pg, insights.NewExecutor(s.ch))
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $3, 'project'), ($2, $3, 'other')", s.project, s.other, org)
	return s
}

func (s *store) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (s *store) create(t *testing.T, name string, events ...*commonv1.EventFilter) SavedEvent {
	t.Helper()
	e, err := s.Create(t.Context(), s.project, name, events)
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return e
}

func (s *store) delete(t *testing.T, e SavedEvent) {
	t.Helper()
	if err := s.Delete(t.Context(), s.project, e.ID, e.Version); err != nil {
		t.Fatalf("delete %q: %v", e.DisplayName, err)
	}
}

// insertDeleted gives the project n saved events that were deleted a minute apart, "Saved 1" last.
func (s *store) insertDeleted(t *testing.T, n int) {
	t.Helper()
	s.exec(t, `insert into saved_events (id, project_id, display_name, events, delete_time)
		select lpad(i::text, 20, '0'), $1, 'Saved ' || i, '[{"kind": "signup"}]', now() - i * interval '1 minute' from generate_series(1, $2) i`, s.project, n)
}

// check fails unless the project's saved events are want, in order.
func (s *store) check(t *testing.T, project string, want ...SavedEvent) {
	t.Helper()
	got, err := s.List(t.Context(), project, false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !slices.EqualFunc(got, want, same) {
		t.Errorf("saved events = %v, want %v", got, want)
	}
}

func same(a, b SavedEvent) bool {
	return a.ID == b.ID && a.DisplayName == b.DisplayName && a.Version == b.Version && a.DeleteTime.Equal(b.DeleteTime) &&
		slices.EqualFunc(a.Events, b.Events, func(a, b *commonv1.EventFilter) bool { return proto.Equal(a, b) })
}

// did is every event of a kind.
func did(kind string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
}

// viewed is a page view of one of paths.
func viewed(paths ...string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{
		Kind: proto.String("page_view"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
			Values:   paths,
		}.Build()},
	}.Build()
}

func TestSaveListChangeDelete(t *testing.T) {
	s := newStore(t)
	signedUp := s.create(t, "  Signed up ", viewed("/welcome", "/welcome/"), did("account_created"))
	demo := s.create(t, "asked for a demo", did("demo_requested"))
	if want := (SavedEvent{
		ID: signedUp.ID, DisplayName: "Signed up", Version: 1,
		Events: []*commonv1.EventFilter{viewed("/welcome", "/welcome/"), did("account_created")},
	}); !same(signedUp, want) {
		t.Errorf("created %v, want %v", signedUp, want)
	}
	s.check(t, s.project, demo, signedUp)

	renamed, err := s.Update(t.Context(), s.project, demo.ID, 1, " Wants a demo ", nil)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if want := (SavedEvent{ID: demo.ID, DisplayName: "Wants a demo", Version: 2, Events: demo.Events}); !same(renamed, want) {
		t.Errorf("renamed = %v, want %v", renamed, want)
	}
	events := []*commonv1.EventFilter{did("demo_requested"), viewed("/demo/thanks")}
	changed, err := s.Update(t.Context(), s.project, demo.ID, 2, "", events)
	if err != nil {
		t.Fatalf("change the events: %v", err)
	}
	if want := (SavedEvent{ID: demo.ID, DisplayName: "Wants a demo", Version: 3, Events: events}); !same(changed, want) {
		t.Errorf("with other events = %v, want %v", changed, want)
	}
	s.check(t, s.project, signedUp, changed)

	s.delete(t, signedUp)
	s.check(t, s.project, changed)
	all, err := s.List(t.Context(), s.project, true)
	if err != nil || len(all) != 2 {
		t.Fatalf("list with the deleted = %v, %v, want 2", all, err)
	}
	gone := all[1]
	if ago := time.Since(gone.DeleteTime); ago < -time.Minute || ago > time.Minute {
		t.Errorf("deleted %v ago, want just now", ago)
	}
	if want := (SavedEvent{
		ID: signedUp.ID, DisplayName: "Signed up", Version: 2, DeleteTime: gone.DeleteTime, // a filter can name a person, so none stays
	}); !same(all[0], changed) || !same(gone, want) {
		t.Errorf("list with the deleted = %v, want %v and then %v", all, changed, want)
	}

	s.exec(t, "delete from projects where id = $1", s.project)
	if all, err := s.List(t.Context(), s.project, true); err != nil || len(all) != 0 {
		t.Errorf("list of a deleted project = %v, %v, want none", all, err)
	}
}

func TestTwoPeopleChangeOne(t *testing.T) {
	s := newStore(t)
	e := s.create(t, "Signed up", did("account_created"))
	first, err := s.Update(t.Context(), s.project, e.ID, 1, "", []*commonv1.EventFilter{did("account_created"), viewed("/welcome")})
	if err != nil {
		t.Fatalf("the first change: %v", err)
	}
	if _, err := s.Update(t.Context(), s.project, e.ID, 1, "Joined us", nil); !errors.Is(err, ErrChanged) {
		t.Errorf("the second change = %v, want ErrChanged", err)
	}
	if err := s.Delete(t.Context(), s.project, e.ID, 1); !errors.Is(err, ErrChanged) {
		t.Errorf("a delete at the old version = %v, want ErrChanged", err)
	}
	if _, err := s.Update(t.Context(), s.other, e.ID, 2, "Mine", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("another project's change = %v, want ErrNotFound", err)
	}
	if err := s.Delete(t.Context(), s.other, e.ID, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("another project's delete = %v, want ErrNotFound", err)
	}
	s.check(t, s.other)
	s.check(t, s.project, first)

	s.delete(t, first)
	for _, version := range []int64{2, 3} {
		if _, err := s.Update(t.Context(), s.project, e.ID, version, "Signed up", first.Events); !errors.Is(err, ErrNotFound) {
			t.Errorf("a change of a deleted one at version %d = %v, want ErrNotFound", version, err)
		}
		if err := s.Delete(t.Context(), s.project, e.ID, version); !errors.Is(err, ErrNotFound) {
			t.Errorf("a delete of a deleted one at version %d = %v, want ErrNotFound", version, err)
		}
	}
}

func TestNames(t *testing.T) {
	s := newStore(t)
	signedUp := s.create(t, "Signed up", did("account_created"))
	demo := s.create(t, "demo_requested", did("contact_submitted"))
	came := func(project, kind string) testutil.Event {
		return testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: "ada", Kind: kind, SessionID: uuid.NewString(), OccurTime: time.Now(),
		}
	}
	testutil.InsertEvents(t.Context(), t, s.ch,
		came(s.project, "account_created"), came(s.project, "demo_requested"), came(s.other, "trial_started"))

	if _, err := s.Create(t.Context(), s.project, " signed UP", []*commonv1.EventFilter{did("signup")}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("a second one of the name = %v, want ErrNameTaken", err)
	}
	if _, err := s.Create(t.Context(), s.project, " account_created", []*commonv1.EventFilter{did("signup")}); !errors.Is(err, ErrEventName) {
		t.Errorf("one with an event's name = %v, want ErrEventName", err)
	}
	for name, want := range map[string]error{"SIGNED UP": ErrNameTaken, "account_created": ErrEventName} {
		if _, err := s.Update(t.Context(), s.project, demo.ID, 1, name, nil); !errors.Is(err, want) {
			t.Errorf("renaming to %q = %v, want %v", name, err, want)
		}
	}
	// An event of its name has come in since it was saved. A create sent again still has to read as one that worked.
	if _, err := s.Create(t.Context(), s.project, "demo_requested", demo.Events); !errors.Is(err, ErrNameTaken) {
		t.Errorf("creating one with an event's name again = %v, want ErrNameTaken", err)
	}
	// Its name was free when it was saved, so an event of that name since then doesn't keep it from changing.
	demo, err := s.Update(t.Context(), s.project, demo.ID, 1, "demo_requested", []*commonv1.EventFilter{did("demo_requested")})
	if err != nil {
		t.Fatalf("changing the events of one with an event's name: %v", err)
	}
	capital := s.create(t, "Account_created", did("signup"))
	trial := s.create(t, "trial_started", did("signup"))
	s.check(t, s.project, capital, demo, signedUp, trial)

	s.delete(t, signedUp)
	again := s.create(t, "signed up", did("signup"))
	s.check(t, s.project, capital, demo, again, trial)
}

func TestLimit(t *testing.T) {
	s := newStore(t)
	first := s.create(t, "Signed up", did("account_created"))
	s.exec(t, `insert into saved_events (id, project_id, display_name, events)
		select lpad(i::text, 20, '0'), $1, 'Saved ' || i, '[{"kind": "signup"}]' from generate_series(1, $2) i`, s.project, MaxPerProject-2)

	// There is room for one more, and somebody is saving it. Who comes next has to wait to see whether it takes the room.
	other, err := s.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(t.Context()) }()
	if err := dbwrite.New(other).LockProjectForSavedEvents(t.Context(), s.project); err != nil {
		t.Fatal(err)
	}
	next := make(chan error, 1)
	go func() {
		_, err := s.Create(t.Context(), s.project, "One too many", []*commonv1.EventFilter{did("signup")})
		next <- err
	}()
	for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-next:
			t.Fatalf("a create beside another one = %v before that one ended, want it to wait", err)
		default:
		}
		if err := s.pg.QueryRow(t.Context(), `select exists (select 1 from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock')`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.Exec(t.Context(), `insert into saved_events (id, project_id, display_name, events)
		values (lpad('last', 20, '0'), $1, 'The last', '[{"kind": "signup"}]')`, s.project); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-next; !errors.Is(err, ErrLimit) {
		t.Errorf("a create after the last one = %v, want ErrLimit", err)
	}

	// A create sent again has to read as one that worked, not as one too many.
	for _, name := range []string{"Signed up", "signed UP"} {
		if _, err := s.Create(t.Context(), s.project, name, first.Events); !errors.Is(err, ErrNameTaken) {
			t.Errorf("creating %s again = %v, want ErrNameTaken", name, err)
		}
	}
	s.delete(t, first)
	s.create(t, "Joined us", did("account_created"))
}

func TestWhatCantBeStored(t *testing.T) {
	s := newStore(t)
	e := s.create(t, "Signed up", did("account_created"))
	for name, event := range map[string]*commonv1.EventFilter{
		"a NUL":      viewed("/wel\x00come"),
		"over 8 KiB": viewed(strings.Repeat("a", 8<<10)),
	} {
		events := []*commonv1.EventFilter{did("account_created"), event}
		var invalid *InvalidError
		if _, err := s.Create(t.Context(), s.project, name, events); !errors.As(err, &invalid) || invalid.Message == "" {
			t.Errorf("create with %s = %v, want an InvalidError with a message", name, err)
		}
		if _, err := s.Update(t.Context(), s.project, e.ID, 1, "", events); !errors.As(err, &invalid) || invalid.Message == "" {
			t.Errorf("update to %s = %v, want an InvalidError with a message", name, err)
		}
	}
	s.check(t, s.project, e)
}

func TestLastDeletedStay(t *testing.T) {
	s := newStore(t)
	s.insertDeleted(t, 100)
	s.exec(t, `insert into saved_events (id, project_id, display_name, events, delete_time)
		values (lpad('1', 20, 'b'), $1, 'Theirs', '[{"kind": "signup"}]', now() - interval '1 year')`, s.other)
	kept := s.create(t, "Signed up", did("account_created"))
	s.delete(t, s.create(t, "Asked for a demo", did("demo_requested")))

	all, err := s.List(t.Context(), s.project, true)
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string) bool {
		return slices.ContainsFunc(all, func(e SavedEvent) bool { return e.DisplayName == name })
	}
	if len(all) != 101 || !same(all[0], kept) || !has("Asked for a demo") || !has("Saved 99") || has("Saved 100") {
		t.Errorf("%d listed, want the one that isn't deleted and the last 100 that are", len(all))
	}
	if theirs, err := s.List(t.Context(), s.other, true); err != nil || len(theirs) != 1 {
		t.Errorf("the other project's = %v, %v, want the one it deleted", theirs, err)
	}
}

// cantDrop is a database that fails to drop the oldest deleted saved events. Whoever asked has left by then.
type cantDrop struct {
	*pgxpool.Pool
	leave context.CancelFunc
}

func (db cantDrop) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "-- name: DropDeletedSavedEvents ") {
		db.leave()
		return pgconn.CommandTag{}, errors.New("no connection")
	}
	return db.Pool.Exec(ctx, sql, args...)
}

// By the time the oldest are dropped, the saved event is deleted. Whoever heard of a failure would try again, and hear that
// there is no such saved event.
func TestDeletedThoughTheOldestStay(t *testing.T) {
	s := newStore(t)
	s.insertDeleted(t, 100)
	signedUp, demo := s.create(t, "Signed up", did("account_created")), s.create(t, "Asked for a demo", did("demo_requested"))
	wantDeleted := func(want int) {
		t.Helper()
		all, err := s.List(t.Context(), s.project, true)
		if deleted := slices.DeleteFunc(all, func(e SavedEvent) bool { return e.DeleteTime.IsZero() }); err != nil || len(deleted) != want {
			t.Errorf("%d deleted ones, %v, want %d", len(deleted), err, want)
		}
	}
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	spans := tracetest.NewInMemoryExporter()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	t.Cleanup(func() { _ = traces.Shutdown(context.Background()) })

	ctx, leave := context.WithCancel(correlation.WithID(t.Context(), "request"))
	ctx, span := traces.Tracer("test").Start(ctx, "delete")
	if err := NewService(cantDrop{s.pg, leave}, nil).Delete(ctx, s.project, signedUp.ID, signedUp.Version); err != nil {
		t.Errorf("delete = %v, want none", err)
	}
	span.End()
	s.check(t, s.project, demo)
	wantDeleted(101)
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "no connection") {
		t.Errorf("logged %q, want why the oldest stay", logs.String())
	}
	if recorded := spans.GetSpans()[0].Events; len(recorded) != 1 { // a canceled request records none of its own
		t.Errorf("recorded %v, want why the oldest stay", recorded)
	}

	s.delete(t, demo) // it drops what the last one left
	wantDeleted(100)
}

// A newer server's saved event must still list after a rollback, or every one of the project would be gone with it.
func TestListDropsUnknownFields(t *testing.T) {
	s := newStore(t)
	e := s.create(t, "Signed up", did("account_created"))
	s.exec(t, `update saved_events set events = jsonb_set(events, '{0,addedLater}', '1') where id = $1`, e.ID)
	s.check(t, s.project, e)
}
