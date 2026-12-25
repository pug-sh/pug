package weekly

import (
	"testing"
	"time"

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

// Off, it opens no connection.
func TestRunWhileOff(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://127.0.0.1:1/pug")
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
	for _, off := range []string{"", "false"} {
		t.Setenv("PUG_WEEKLY_EMAILS_ENABLED", off)
		if err := Run(t.Context()); err != nil {
			t.Errorf("Run with the setting at %q: %v", off, err)
		}
	}
}

// stack is what Run reads: a week that is old enough for a pass to empty it.
type stack struct {
	pg   *testutil.TestPostgres
	week string
}

func setupStack(t *testing.T) stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := stack{pg: testutil.SetupPostgres(t), week: xid.New().String()}
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", testutil.SetupClickHouse(t).URL)
	t.Setenv("PUG_WEEKLY_EMAILS_ENABLED", "true")
	org, project, created := xid.New().String(), xid.New().String(), time.Now().AddDate(0, 0, -8)
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", project, org)
	s.exec(t, `insert into week_summaries (id, project_id, week, quiet, details, create_time) values ($1, $2, $3, true, '{"quiet": true}', $4)`,
		s.week, project, created, created)
	return s
}

func (s stack) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// wantPass checks whether a pass ran.
func (s stack) wantPass(t *testing.T, want bool) {
	t.Helper()
	var emptied bool
	if err := s.pg.PgW.QueryRow(t.Context(), "select details = '{}' from week_summaries where id = $1", s.week).Scan(&emptied); err != nil {
		t.Fatalf("read the week: %v", err)
	}
	if emptied != want {
		t.Errorf("a pass ran = %t, want %t", emptied, want)
	}
}

func TestRunPasses(t *testing.T) {
	s := setupStack(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.wantPass(t, true)
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockWeekly)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	s.wantPass(t, false)
}

// A dependency that won't come up fails the run, the CronJob's only signal.
func TestRunFailsWithoutAStore(t *testing.T) {
	for _, tc := range []struct{ name, env, value string }{
		{"no Postgres", "DATABASE_URL", "postgres://127.0.0.1:1/pug"},
		{"no ClickHouse", "CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupStack(t)
			t.Setenv(tc.env, tc.value)
			if err := Run(t.Context()); err == nil {
				t.Error("Run = nil, want an error")
			}
			s.wantPass(t, false)
		})
	}
}

// The pools record their own failures on the pass's span.
func TestRunRecordsAPoolFailureOnce(t *testing.T) {
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	t.Setenv("PUG_WEEKLY_EMAILS_ENABLED", "true")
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
				if span.Name == "weekly.pass" {
					recorded += len(span.Events)
				}
			}
			if recorded != 1 {
				t.Errorf("the pass's span has %d errors, want the failure once", recorded)
			}
		})
	}
}
