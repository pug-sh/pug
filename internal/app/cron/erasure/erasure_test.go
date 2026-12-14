package erasure

import (
	"context"
	"testing"
	"time"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// A request pending two hours sets off the server's startup check. One pass freezes it and queues
// its deletes. ClickHouse finishes a delete on a table with no rows as soon as it is queued, so
// the next pass completes the request, and publishes its mail to the org's admin through NATS.
func TestRunCarriesARequestThrough(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := setupStack(t)
	id := seedRequest(t, pg, time.Now().Add(-2*time.Hour))
	seedAdmin(t, pg, id)

	if !stalled(t, pg) {
		t.Fatal("a request pending for two hours is not reported as stalled")
	}
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := status(t, pg, id); got != "processing" {
		t.Errorf("status %q, want processing", got)
	}
	if !query[bool](t, pg, "select batch_id is not null from compliance_requests where id = $1", id) {
		t.Error("the request's deletes were not queued")
	}
	if stalled(t, pg) {
		t.Error("still reported as stalled after the pass")
	}

	if err := Run(t.Context()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got := status(t, pg, id); got != "completed" {
		t.Errorf("status %q after the second pass, want completed", got)
	}
	// A notice is marked sent only once every one of its jobs published.
	if !query[bool](t, pg, `select n.sent_at is not null from compliance_requests r
		join erasure_notices n on n.id = r.notice_id where r.id = $1`, id) {
		t.Error("the request's notice was not sent")
	}
}

// Only an erase request still pending an hour after it was made is stalled: one the pass froze is
// moving, and an export is not the pass's.
func TestStalledCoversOnlyLongPendingErasures(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	id := seedRequest(t, pg, time.Now())
	for _, tc := range []struct {
		kind, status, age string
		want              bool
	}{
		{kind: "erase", status: "pending", age: "2 hours", want: true},
		{kind: "erase", status: "pending", age: "50 minutes", want: false},
		{kind: "erase", status: "processing", age: "2 hours", want: false},
		{kind: "erase", status: "failed", age: "2 hours", want: false},
		{kind: "export", status: "pending", age: "2 hours", want: false},
	} {
		if _, err := pg.PgW.Exec(t.Context(),
			"update compliance_requests set kind = $1, status = $2, requested_at = now() - $3::interval where id = $4",
			tc.kind, tc.status, tc.age, id); err != nil {
			t.Fatalf("update the request: %v", err)
		}
		if got := stalled(t, pg); got != tc.want {
			t.Errorf("%s %s for %s: stalled = %t, want %t", tc.kind, tc.status, tc.age, got, tc.want)
		}
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := setupStack(t)
	id := seedRequest(t, pg, time.Now().Add(-2*time.Hour))

	ctx := t.Context()
	holder, err := pg.PgW.Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder tx: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(ctx, int64(cron.LockErasure)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}

	if err := Run(ctx); err != nil {
		t.Fatalf("Run = %v, want nil while another pass holds the lock", err)
	}
	if got := status(t, pg, id); got != "pending" {
		t.Errorf("status %q, want pending: the pass ran beside the lock holder", got)
	}
}

// A dependency that won't come up fails the run, the CronJob's only signal.
func TestRunFailsWithoutItsDependencies(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	for _, env := range []string{"CLICKHOUSE_URL", "NATS_URL"} {
		t.Run(env, func(t *testing.T) {
			pg := setupStack(t)
			id := seedRequest(t, pg, time.Now().Add(-2*time.Hour))
			dead := map[string]string{
				"CLICKHOUSE_URL": "clickhouse://127.0.0.1:1/default",
				"NATS_URL":       "nats://127.0.0.1:1",
			}[env]
			t.Setenv(env, dead)

			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want the failure that is the CronJob's only signal")
			}
			if got := status(t, pg, id); got != "pending" {
				t.Errorf("status %q, want pending: the pass ran without %s", got, env)
			}
		})
	}
}

// The pass's span carries each failure once. A pool and a step record their own errors on it, so
// Run records only what nothing under it did, such as a NATS that won't connect.
func TestRunRecordsEachFailureOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	// The first SetupSDK installs a noop provider; later ones keep whatever is installed.
	if _, err := telemetry.SetupSDK(t.Context()); err != nil {
		t.Fatalf("SetupSDK: %v", err)
	}

	for name, fail := range map[string]func(t *testing.T, pg *testutil.TestPostgres){
		"clickhouse": func(t *testing.T, _ *testutil.TestPostgres) {
			t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
		},
		"nats": func(t *testing.T, _ *testutil.TestPostgres) {
			t.Setenv("NATS_URL", "nats://127.0.0.1:1")
		},
		"a step": func(t *testing.T, pg *testutil.TestPostgres) {
			if _, err := pg.PgW.Exec(t.Context(), "drop table erasure_notices cascade"); err != nil {
				t.Fatalf("drop erasure_notices: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			pg := setupStack(t)
			fail(t, pg)
			spans := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
			old := otel.GetTracerProvider()
			otel.SetTracerProvider(tp)
			t.Cleanup(func() {
				otel.SetTracerProvider(old)
				_ = tp.Shutdown(context.Background())
			})

			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want a failure")
			}

			var recorded []string
			for _, span := range spans.GetSpans() {
				if span.Name != "erasure.pass" {
					continue
				}
				for _, e := range span.Events {
					if e.Name != "exception" {
						continue
					}
					for _, a := range e.Attributes {
						if a.Key == "exception.message" {
							recorded = append(recorded, a.Value.AsString())
						}
					}
				}
			}
			if len(recorded) != 1 {
				t.Errorf("erasure.pass records %d exceptions, want the failure once: %q", len(recorded), recorded)
			}
		})
	}
}

// setupStack points Run at a fresh Postgres, ClickHouse and NATS.
func setupStack(t *testing.T) *testutil.TestPostgres {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	nc := testutil.SetupNATS(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	t.Setenv("NATS_URL", nc.URL)
	return pg
}

// seedRequest records a pending erase request in a new project, made at.
func seedRequest(t *testing.T, pg *testutil.TestPostgres, at time.Time) string {
	t.Helper()
	ctx := t.Context()
	w := dbwrite.New(pg.PgW)
	orgID, projectID, id := xid.New().String(), xid.New().String(), xid.New().String()
	if _, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Org"}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	if _, err := w.CreateProject(ctx, dbwrite.CreateProjectParams{ID: projectID, OrgID: orgID, DisplayName: "Web shop"}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if _, err := pg.PgW.Exec(ctx,
		"insert into compliance_requests (id, project_id, kind, external_id, status, requested_at) values ($1, $2, 'erase', 'person@example.com', 'pending', $3)",
		id, projectID, at); err != nil {
		t.Fatalf("record the request: %v", err)
	}
	return id
}

// seedAdmin makes a new customer an admin of the org request id was made in.
func seedAdmin(t *testing.T, pg *testutil.TestPostgres, id string) {
	t.Helper()
	customerID := xid.New().String()
	if _, err := pg.PgW.Exec(t.Context(), `insert into customers (id, email, display_name, password_hash, picture_uri)
		values ($1, $2, 'Admin', '', '')`, customerID, customerID+"@example.com"); err != nil {
		t.Fatalf("create the customer: %v", err)
	}
	if _, err := pg.PgW.Exec(t.Context(), `insert into org_members (org_id, customer_id, role)
		select p.org_id, $1, 'ORG_ROLE_ADMIN' from compliance_requests r join projects p on p.id = r.project_id
		where r.id = $2`, customerID, id); err != nil {
		t.Fatalf("make the customer an admin: %v", err)
	}
}

// query reads the one value sql returns.
func query[T any](t *testing.T, pg *testutil.TestPostgres, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := pg.PgRO.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func stalled(t *testing.T, pg *testutil.TestPostgres) bool {
	t.Helper()
	found, err := dbread.New(pg.PgRO).HasStalledEraseRequests(t.Context())
	if err != nil {
		t.Fatalf("HasStalledEraseRequests: %v", err)
	}
	return found
}

func status(t *testing.T, pg *testutil.TestPostgres, id string) string {
	t.Helper()
	return query[string](t, pg, "select status from compliance_requests where id = $1", id)
}
