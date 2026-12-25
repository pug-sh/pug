package ideas

import (
	"fmt"
	"testing"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// stack is what Run reads: a project with an idea that was never tested.
type stack struct {
	pg            *testutil.TestPostgres
	ch            *testutil.TestClickHouse
	project, idea string
}

func setupStack(t *testing.T) stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := stack{pg: testutil.SetupPostgres(t), ch: testutil.SetupClickHouse(t), project: xid.New().String(), idea: xid.New().String()}
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", s.ch.URL)
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", s.project, org)
	s.exec(t, `insert into ideas (id, project_id, event, outcome, event_key, outcome_key, tried_count)
		values ($1, $2, '{"kind": "invite_sent"}', '{"sameDayEvent": {"event": {"kind": "signup"}}}', 'event', 'outcome', 1)`, s.idea, s.project)
	return s
}

func (s stack) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// want checks whether the idea was tested, and whether the job is known to have run.
func (s stack) want(t *testing.T, tested, ran bool) {
	t.Helper()
	var got bool
	if err := s.pg.PgW.QueryRow(t.Context(), "select test_time is not null from ideas where id = $1", s.idea).Scan(&got); err != nil {
		t.Fatal(err)
	}
	last, err := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobIdeas).LastRun(t.Context(), cron.TaskTestIdeas)
	if err != nil {
		t.Fatal(err)
	}
	if got != tested || last.IsZero() == ran {
		t.Errorf("tested = %t, last run at %v, want tested = %t and a run = %t", got, last, tested, ran)
	}
}

func TestRun(t *testing.T) {
	s := setupStack(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, true, true)
}

// The page says from when it was last done whether anybody tests at night, also in a project whose first idea is new.
func TestRunWithNothingToTest(t *testing.T) {
	s := setupStack(t)
	s.exec(t, "update ideas set delete_time = now(), event = null, outcome = null where id = $1", s.idea)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, false, true)
}

// Nobody waits for its answers, so its queries leave most of ClickHouse's cores to those who do, and get 2 minutes each.
func TestRunIsGentle(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_INSIGHTS_MAX_MEMORY_USAGE", "5000000000")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := s.ch.Conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var cores, seconds uint64
	var sent []string
	if err := s.ch.Conn.QueryRow(t.Context(), `SELECT toUInt64(getSetting('max_threads')),
		max(toUInt64OrZero(Settings['max_execution_time'])),
		groupUniqArray(Settings['max_threads'] || ' threads, ' || Settings['max_memory_usage'] || ' bytes') FROM system.query_log
		WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND position(query, ?) > 0
		AND position(query, 'query_log') = 0`, s.project).Scan(&cores, &seconds, &sent); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d threads, 5000000000 bytes", max(1, cores/4)); len(sent) != 1 || sent[0] != want {
		t.Errorf("its queries ran with %q, want %q", sent, want)
	}
	if seconds < 60 || seconds > 125 { // the driver adds 5
		t.Errorf("ClickHouse gave a query %d seconds, want 2 minutes", seconds)
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockIdeas)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	s.want(t, false, false)
}

// A pass that tested nothing, or a dependency that won't come up, fails the run, the CronJob's only signal.
func TestRunFails(t *testing.T) {
	for name, breaks := range map[string]func(t *testing.T, s stack) error{
		"no events table": func(t *testing.T, s stack) error { return s.ch.Conn.Exec(t.Context(), "drop table events") },
		"no Postgres":     func(t *testing.T, _ stack) error { t.Setenv("DATABASE_URL", "postgres://127.0.0.1:1/pug"); return nil },
		"no ClickHouse": func(t *testing.T, _ stack) error {
			t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := setupStack(t)
			if err := breaks(t, s); err != nil {
				t.Fatal(err)
			}
			if err := Run(t.Context()); err == nil {
				t.Error("Run = nil, want an error")
			}
			s.want(t, false, false)
		})
	}
}

// The pools record their own failures on the pass's span.
func TestRunRecordsAPoolFailureOnce(t *testing.T) {
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
	for name, url := range map[string]string{
		"a Postgres address that can't be read": "postgres://127.0.0.1:port/pug",
		"no ClickHouse":                         "postgres://127.0.0.1:1/pug",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", url)
			spans := tracetest.NewInMemoryExporter()
			old := otel.GetTracerProvider()
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)))
			defer otel.SetTracerProvider(old)

			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want an error")
			}
			recorded := 0
			for _, span := range spans.GetSpans() {
				if span.Name == "ideas.pass" {
					recorded += len(span.Events)
				}
			}
			if recorded != 1 {
				t.Errorf("the pass's span has %d errors, want the failure once", recorded)
			}
		})
	}
}
