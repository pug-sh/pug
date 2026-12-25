package releases

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// Off, the default, a pass opens no database, so it can't read or store anything. On, it fails at this address, which
// can't be parsed.
func TestOffDoesNothing(t *testing.T) {
	const enabled = "PUG_RELEASE_READER_ENABLED"
	t.Setenv("DATABASE_URL", "no address")
	t.Setenv(enabled, "true")
	if err := Run(t.Context()); err == nil {
		t.Error("on, the pass did without a database")
	}
	t.Setenv(enabled, "false")
	if err := Run(t.Context()); err != nil {
		t.Errorf("off, the pass failed: %v", err)
	}
	if err := os.Unsetenv(enabled); err != nil { // t.Setenv puts back what was there
		t.Fatal(err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("by default, the pass did something: %v", err)
	}
}

// The pools record their own failures on the pass's span.
func TestRunRecordsAPoolFailureOnce(t *testing.T) {
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	t.Setenv("PUG_RELEASE_READER_ENABLED", "true")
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
				if span.Name == "releases.pass" {
					recorded += len(span.Events)
				}
			}
			if recorded != 1 {
				t.Errorf("the pass's span has %d errors, want the failure once", recorded)
			}
		})
	}
}

func TestRunPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg, ch := testutil.SetupPostgres(t), testutil.SetupClickHouse(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	t.Setenv("PUG_RELEASE_READER_ENABLED", "true")

	org, project := xid.New().String(), xid.New().String()
	if _, err := pg.PgW.Exec(t.Context(), "insert into orgs (id, display_name) values ($1, 'org')", org); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.PgW.Exec(t.Context(), "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", project, org); err != nil {
		t.Fatal(err)
	}
	events := make([]testutil.Event, 20)
	for i := range events {
		events[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: fmt.Sprintf("p%d", i), Kind: "app_open", SessionID: uuid.NewString(),
			Auto: map[string]string{"$platform": "ios", "$appVersion": "2.3.0"}, OccurTime: time.Now().Add(-time.Hour),
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var stored int
	if err := pg.PgW.QueryRow(t.Context(), "select count(*) from releases where project_id = $1 and version = '2.3.0'", project).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Errorf("the pass stored the app's version %d times, want once", stored)
	}
}
