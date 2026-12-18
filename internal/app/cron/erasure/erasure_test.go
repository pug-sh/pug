package erasure

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	"github.com/pug-sh/pug/internal/deps/redis"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// A request pending two hours sets off the server's startup check. One pass freezes it and queues
// its deletes. ClickHouse finishes a delete on a table with no rows as soon as it is queued, so
// the next pass completes the request.
func TestRunCarriesARequestThrough(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := setupStack(t)
	id := seedRequest(t, pg, time.Now().Add(-2*time.Hour))
	answerStored := storeAnswer(t, query[string](t, pg, "select project_id from compliance_requests where id = $1", id))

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
	if !answerStored() {
		t.Error("the project's stored answer is gone before the request's deletes are done")
	}

	if err := Run(t.Context()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got := status(t, pg, id); got != "completed" {
		t.Errorf("status %q after the second pass, want completed", got)
	}
	if answerStored() {
		t.Error("the project's stored answer outlived the request")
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
func TestRunFailsWithoutAStore(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	for _, tc := range []struct{ name, env, value string }{
		{"no ClickHouse", "CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default"},
		{"no Redis", "REDIS_URL", "redis://127.0.0.1:1"},
		{"no REDIS_URL", "REDIS_URL", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg := setupStack(t)
			id := seedRequest(t, pg, time.Now().Add(-2*time.Hour))
			t.Setenv(tc.env, tc.value)

			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want the failure that is the CronJob's only signal")
			}
			if got := status(t, pg, id); got != "pending" {
				t.Errorf("status %q, want pending: the pass ran without a store", got)
			}
		})
	}
}

// The pass's span carries each failure once. A pool and a step record their own errors on it, so
// Run records only what nothing under it did.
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
		"redis": func(t *testing.T, _ *testutil.TestPostgres) {
			t.Setenv("REDIS_URL", "redis://127.0.0.1:1")
		},
		"a step": func(t *testing.T, pg *testutil.TestPostgres) {
			if _, err := pg.PgW.Exec(t.Context(), "drop table erasure_batches cascade"); err != nil {
				t.Fatalf("drop erasure_batches: %v", err)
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

// setupStack points Run at a fresh Postgres, ClickHouse and Redis.
func setupStack(t *testing.T) *testutil.TestPostgres {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	t.Setenv("REDIS_URL", testutil.SetupRedis(t).URL)
	return pg
}

// storeAnswer stores an answer that can hold a person's id for projectID, in setupStack's Redis,
// and returns what says whether it is still there.
func storeAnswer(t *testing.T, projectID string) func() bool {
	t.Helper()
	rd, err := redis.NewFromConfig(t.Context(), &redis.Config{URL: os.Getenv("REDIS_URL")})
	if err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	t.Cleanup(func() { rd.Close(context.Background()) })
	store := tilecache.NewStore(rd.Unwrap())

	now := time.Now()
	q, ok := tilecache.NewQuestion(projectID, insightsv1.QueryRequest_builder{
		Spec:        insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum()}.Build(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(now.AddDate(0, 0, -30)), To: timestamppb.New(now)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build(), now)
	if !ok {
		t.Fatal("the question's answer isn't kept")
	}
	if _, err := store.Put(t.Context(), q, "", insightsv1.QueryResponse_builder{
		UserFlow:   &insightsv1.UserFlowResult{},
		ComputedAt: timestamppb.New(now),
	}.Build(), false, now); err != nil {
		t.Fatalf("store an answer: %v", err)
	}
	return func() bool {
		t.Helper()
		st, err := store.Look(t.Context(), q, time.Time{})
		if err != nil {
			t.Fatalf("look up the answer: %v", err)
		}
		return st.Answer != nil
	}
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
