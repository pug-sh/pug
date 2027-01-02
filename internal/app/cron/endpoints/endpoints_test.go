package endpoints

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/cron"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// stack is what Run reads: a project whose admin has entered a proxy, and pug at its own address.
type stack struct {
	pg                *testutil.TestPostgres
	project, endpoint string
}

func setupStack(t *testing.T) stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := stack{pg: testutil.SetupPostgres(t), project: xid.New().String(), endpoint: xid.New().String()}
	prover, err := coreendpoints.NewProver([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	pug := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req endpointv1.CheckRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Errorf("read the call: %v", err)
		}
		answer, _ := proto.Marshal(endpointv1.CheckResponse_builder{Proof: prover.Prove(req.GetChallenge())}.Build())
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(answer)
	}))
	t.Cleanup(pug.Close)
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("NATS_URL", "nats://127.0.0.1:1") // only a proxy that is due needs it
	t.Setenv("PUG_JWT_SECRET_KEY", "secret")
	t.Setenv("PUG_API_BASE_URL", pug.URL)

	org, admin := xid.New().String(), xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", s.project, org)
	s.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri, email_verified_at) values ($1, '', 'ada@example.com', '', '', now())", admin)
	s.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, 'ORG_ROLE_ADMIN')", org, admin)
	return s
}

func (s stack) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// enter adds a proxy that worked ten minutes ago and has failed since. Nobody answers at its address.
func (s stack) enter(t *testing.T) {
	t.Helper()
	s.exec(t, `insert into endpoints (id, project_id, kind, address, told, answer_time, event_time, check_time, problem, problem_time, problem_count)
		values ($1, $2, 'proxy', '127.0.0.1:1/data', 'works', now() - interval '15 minutes', now() - interval '15 minutes',
			now() - interval '5 minutes', 'unreachable', now() - interval '10 minutes', 2)`, s.endpoint, s.project)
}

// want checks how many calls to the proxy have failed, what its people last heard, and whether the job is known to have run.
func (s stack) want(t *testing.T, failed int, told string, ran bool) {
	t.Helper()
	var gotFailed int
	var gotTold string
	if err := s.pg.PgW.QueryRow(t.Context(), "select coalesce(sum(problem_count), 0), coalesce(min(told), '') from endpoints").Scan(&gotFailed, &gotTold); err != nil {
		t.Fatal(err)
	}
	last, err := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobEndpoints).LastRun(t.Context(), cron.TaskCheckEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	if gotFailed != failed || gotTold != told || last.IsZero() == ran {
		t.Errorf("%d calls failed, people heard %q, last run at %v; want %d, %q and a run = %t", gotFailed, gotTold, last, failed, told, ran)
	}
}

func TestRun(t *testing.T) {
	s, queue := setupStack(t), testutil.SetupNATS(t)
	t.Setenv("NATS_URL", queue.URL)
	s.enter(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, 3, "stopped", true)
	stream, err := queue.JetStream(t).Stream(t.Context(), "misc")
	if err != nil {
		t.Fatal(err)
	}
	if n := stream.CachedInfo().State.Msgs; n != 1 {
		t.Errorf("the queue has %d emails, want one", n)
	}
}

// The server's settings for names are the job's too. Only some of them stop it, as they stop the server, whether or not
// anything is due, and with all of them it calls proxies as before.
func TestRunWithNames(t *testing.T) {
	s, queue := setupStack(t), testutil.SetupNATS(t)
	t.Setenv("NATS_URL", queue.URL)
	t.Setenv("PUG_NAMES_DOMAIN", "names.example.net")
	for _, due := range []int{0, 2} {
		if due > 0 {
			s.enter(t)
		}
		if err := Run(t.Context()); err == nil || !strings.Contains(err.Error(), "PUG_NAMES_CLOUDFLARE_ZONE_ID") {
			t.Errorf("Run = %v, want an error that names the missing setting", err)
		}
		s.want(t, due, map[int]string{2: "works"}[due], false)
	}
	t.Setenv("PUG_NAMES_CLOUDFLARE_ZONE_ID", "zone")
	t.Setenv("PUG_NAMES_CLOUDFLARE_API_TOKEN", "token")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, 3, "stopped", true)
}

// Most servers have no proxy, and no names. The job then needs nothing but Postgres, and Settings may say that it runs. A name
// that is left from before isn't its business.
func TestRunWithoutProxies(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_API_BASE_URL", "")
	s.exec(t, "insert into endpoints (id, project_id, kind, address, target) values ($1, $2, 'name', 'data.example.com', 'x.names.example.net')", s.endpoint, s.project)
	s.exec(t, "insert into edge_names (name, target, drop_time) values ('stats.example.com', 'y.names.example.net', now())")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, 0, "", true)
}

// A name that Cloudflare has to delete is work too, also when nothing has to be checked. The job fails at the queue here, before
// it could ask Cloudflare for anything.
func TestRunWithOnlyANameToDrop(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_NAMES_DOMAIN", "names.example.net")
	t.Setenv("PUG_NAMES_CLOUDFLARE_ZONE_ID", "zone")
	t.Setenv("PUG_NAMES_CLOUDFLARE_API_TOKEN", "token")
	s.exec(t, "insert into edge_names (name, target, drop_time) values ('data.example.com', 'x.names.example.net', now())")
	if err := Run(t.Context()); err == nil {
		t.Error("Run = nil, want an error, since there is no queue")
	}
	s.want(t, 0, "", false)
}

// An outage of Cloudflare's must not have Settings say that nobody looks after the proxies.
func TestRan(t *testing.T) {
	s := setupStack(t)
	waits, gone := fmt.Errorf("%w: HTTP 500", coreendpoints.ErrNamesWait), errors.New("the queue is gone")
	if err := ran(t.Context(), s.pg.PgW, time.Now(), gone); !errors.Is(err, gone) {
		t.Errorf("the queue is gone: %v, want that error", err)
	}
	s.want(t, 0, "", false)
	if err := ran(t.Context(), s.pg.PgW, time.Now(), waits); !errors.Is(err, coreendpoints.ErrNamesWait) {
		t.Errorf("only Cloudflare fails: %v, want its error", err)
	}
	s.want(t, 0, "", true)
}

// Without the server's secret no proxy could be told from one that leads to another pug. A server without proxies needn't
// care, but Settings must not promise anybody that the job works.
func TestRunWithoutTheSecret(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_JWT_SECRET_KEY", "")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run without proxies: %v", err)
	}
	s.want(t, 0, "", false)
	s.enter(t)
	if err := Run(t.Context()); err == nil || !strings.Contains(err.Error(), "PUG_JWT_SECRET_KEY") {
		t.Errorf("Run = %v, want an error that names the setting", err)
	}
	s.want(t, 2, "works", false)
}

// A pass that can't tell people mustn't count as one that ran, and has to fail the run, the CronJob's only signal.
func TestRunWithoutTheQueue(t *testing.T) {
	s := setupStack(t)
	s.enter(t)
	if err := Run(t.Context()); err == nil {
		t.Error("Run = nil, want an error")
	}
	s.want(t, 2, "works", false)
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	s.enter(t)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockEndpoints)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	s.want(t, 2, "works", false)
}
