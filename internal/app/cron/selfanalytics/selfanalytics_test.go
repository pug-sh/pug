package selfanalytics

import (
	"testing"
	"time"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	coreusage "github.com/pug-sh/pug/internal/core/usage"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const setting = "PUG_SELF_ANALYTICS_PROJECT_ID"

// Without a project, a pass opens no database, so it can't read, store or send anything. With one it fails at this address,
// which can't be parsed.
func TestOffDoesNothing(t *testing.T) {
	t.Setenv("DATABASE_URL", "no address")
	t.Setenv(setting, "")
	if err := Run(t.Context()); err != nil {
		t.Errorf("without a project, the pass failed: %v", err)
	}
	t.Setenv(setting, xid.New().String())
	if err := Run(t.Context()); err == nil {
		t.Error("with a project, the pass did without a database")
	}
}

func TestRunPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg, ch, nats := testutil.SetupPostgres(t), testutil.SetupClickHouse(t), testutil.SetupNATS(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	t.Setenv("NATS_URL", nats.URL)
	t.Setenv("PUG_BILLING_ENABLED", "true") // so that events beyond the free ones are news
	org, project, customer := xid.New().String(), xid.New().String(), xid.New().String()
	t.Setenv(setting, project)
	start, end := coreusage.PeriodFor(time.Now(), 1)
	for _, insert := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name, create_time) values ($1, 'org', $2)", []any{org, start}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri, create_time) values ($1, '', 'ada@example.com', '', '', $2)", []any{customer, start}},
		{"insert into org_members (org_id, customer_id, role, create_time) values ($1, $2, 'ORG_ROLE_ADMIN', $3)", []any{org, customer, start}},
		{"insert into usage_periods (org_id, period_start, period_end, event_count) values ($1, $2, $3, 1000000)", []any{org, start, end}},
	} {
		if _, err := pg.PgW.Exec(t.Context(), insert.sql, insert.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(t.Context()); err == nil {
		t.Error("the project doesn't exist, and the pass didn't fail")
	}
	if _, err := pg.PgW.Exec(t.Context(), "insert into projects (id, org_id, display_name, create_time) values ($1, $2, 'project', $3)", project, org, start); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	stream, err := nats.JetStream(t).Stream(t.Context(), "events")
	if err != nil {
		t.Fatal(err)
	}
	if n := stream.CachedInfo().State.Msgs; n != 1 {
		t.Errorf("the queue has %d batches, want one", n)
	}
	var kinds string
	if err := pg.PgW.QueryRow(t.Context(), "select string_agg(kind, ' ' order by kind) from self_analytics_events where sent_time is not null").Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if kinds != "free_events_used_up signup" {
		t.Errorf("the project was told of %q, want the sign-up and, with billing on, the free events", kinds)
	}
}

// What fails is recorded where it arises, on the pass's span, and not a second time by the pass.
func TestRunRecordsAFailureOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	pg, ch, nats := testutil.SetupPostgres(t), testutil.SetupClickHouse(t), testutil.SetupNATS(t)
	works := map[string]string{
		"DATABASE_URL":   pg.PgW.Config().ConnString(),
		"CLICKHOUSE_URL": ch.URL + "?max_untracked_memory=0", // or ClickHouse lets a query's first 4 MiB go
		"NATS_URL":       nats.URL,
		setting:          xid.New().String(),
	}
	for name, broken := range map[string][2]string{
		"without Postgres":           {"DATABASE_URL", "postgres://127.0.0.1:1/pug"},
		"without ClickHouse":         {"CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default"},
		"without NATS":               {"NATS_URL", "nats://127.0.0.1:1"},
		"a query past its memory":    {"PUG_INSIGHTS_MAX_MEMORY_USAGE", "1"},
		"a project that isn't there": {setting, xid.New().String()},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range works {
				t.Setenv(k, v)
			}
			t.Setenv(broken[0], broken[1])
			spans := tracetest.NewInMemoryExporter()
			old := otel.GetTracerProvider()
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)))
			defer otel.SetTracerProvider(old)

			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want an error")
			}
			recorded := 0
			for _, span := range spans.GetSpans() {
				if span.Name == "self_analytics.pass" {
					recorded += len(span.Events)
				}
			}
			if recorded != 1 {
				t.Errorf("the pass's span has %d errors, want the failure once", recorded)
			}
		})
	}
}
