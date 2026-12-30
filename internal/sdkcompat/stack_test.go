package sdkcompat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreprojects "github.com/pug-sh/pug/internal/core/projects"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1/sdkprofilesv1connect"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1/sdkrecordingsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// stack is pug's real server and workers, built from this tree and run against the shared test
// containers, with the erasure pass run every 2s as its CronJob would be. Start one per top-level
// test.
type stack struct {
	BaseURL string // http://127.0.0.1:<port>
	CH      *testutil.TestClickHouse
	PG      *testutil.TestPostgres
}

// project is a fresh project on a stack, with one key of each kind.
type project struct{ ID, PublicKey, PrivateKey string }

// workers are the worker binaries a stack runs: every one an SDK's requests reach.
var workers = []string{"events", "identify", "alias", "upsert"}

// startStack builds pug and starts the server and its workers, with extra settings if given.
// Everything it starts stops when the test ends, before the containers' namespaces are reclaimed.
func startStack(t *testing.T, extra ...string) *stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	nc := testutil.SetupNATS(t)
	rd := testutil.SetupRedis(t)
	root := moduleRoot(t)
	bin := build(t, root)

	// Not os.Environ(): a developer's OTLP endpoint or .env settings must not reach the stack.
	// Billing stays off. Each process runs in a directory of its own, so the NATS configs, the
	// only files the binaries read by a relative default, are named in full.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TMPDIR=" + os.TempDir(),
		"DATABASE_URL=" + pg.PgW.Config().ConnString(),
		"CLICKHOUSE_URL=" + ch.URL,
		"NATS_URL=" + nc.URL,
		"NATS_STREAMS_CONFIG=" + filepath.Join(root, "schema", "nats", "streams.yaml"),
		"NATS_CONSUMERS_CONFIG=" + filepath.Join(root, "schema", "nats", "consumers.yaml"),
		"REDIS_URL=" + rd.URL,
		"PUG_JWT_SECRET_KEY=" + rand.Text(),
		"PUG_DASHBOARD_BASE_URL=http://localhost",
		"PUG_EMAIL_FROM=sdkcompat@example.com",
		"PUG_CRAWLER_RANGES_ENABLED=false",
		"PUG_SERVER_DRAIN_DELAY=0s",
	}
	env = append(env, extra...)
	logs := t.TempDir()
	var procs []*process
	// Registered before the first start, so a start that fails still stops what started.
	t.Cleanup(func() { stop(t, procs) })

	ports := freePorts(t, 1+len(workers))
	procs = append(procs, start(t, bin, "server", logs, slices.Concat(env, []string{"PUG_SERVER_PORT=" + ports[0]})))
	ready := []string{"http://127.0.0.1:" + ports[0] + "/readyz"}
	for i, name := range workers {
		// Each worker serves its probes on an address of its own: the default :8090 collides.
		addr := "127.0.0.1:" + ports[1+i]
		procs = append(procs, start(t, bin, name, logs, slices.Concat(env, []string{"PUG_WORKER_HEALTH_ADDR=" + addr})))
		ready = append(ready, "http://"+addr+"/readyz")
	}
	waitReady(t, procs, ready)
	// The erasures an SDK asks for complete only once the pass has run on them, twice at least.
	runEvery(t, bin, "erasure", logs, env, 2*time.Second)
	return &stack{BaseURL: "http://127.0.0.1:" + ports[0], CH: ch, PG: pg}
}

// moduleRoot is the directory of pug's go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatalf("find the module: %v", err)
	}
	return filepath.Dir(strings.TrimSpace(string(gomod)))
}

// build compiles the stack's binaries from the tree at root into a directory the test removes.
// It runs once per stack rather than once per process: a shared directory would outlive every
// test, and testutil.Main ends in os.Exit, which leaves nothing to remove it. With a warm build
// cache each build is only a relink. The binaries carry no symbol table or DWARF (-s -w), which
// links faster and saves 100 MB; a panic's stack trace needs neither.
func build(t *testing.T, root string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", dir, "./cmd/server",
		"./cmd/workers/events", "./cmd/workers/profile/identify", "./cmd/workers/profile/alias",
		"./cmd/workers/profile/upsert", "./cmd/cron/erasure")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build pug: %v\n%s", err, out)
	}
	return dir
}

// process is one running binary, writing everything it prints to its log.
type process struct {
	name, log string
	cmd       *exec.Cmd
	done      chan struct{} // closed once the process exits
	err       error         // how it exited, once done is closed
}

// exit says how the process exited. Read it only once done is closed.
func (p *process) exit() string {
	if p.err == nil {
		return "exit status 0"
	}
	return p.err.Error()
}

func start(t *testing.T, bin, name, logs string, env []string) *process {
	t.Helper()
	p := &process{name: name, log: filepath.Join(logs, name+".log"), done: make(chan struct{})}
	f, err := os.Create(p.log)
	if err != nil {
		t.Fatalf("create %s's log: %v", name, err)
	}
	p.cmd = exec.Command(filepath.Join(bin, name))
	p.cmd.Env = env
	p.cmd.Dir = t.TempDir()
	p.cmd.Stdout, p.cmd.Stderr = f, f
	if err := p.cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("start %s: %v", name, err)
	}
	go func() {
		p.err = p.cmd.Wait()
		_ = f.Close()
		close(p.done)
	}()
	return p
}

// runEvery runs the binary name now and then every interval until the test ends, appending each
// run's output to one log. A failed run doesn't fail the test, as a worker's errors don't: a test
// that needs what the runs do fails at its own read. When the test failed, it logs how many runs
// failed and the end of that log.
func runEvery(t *testing.T, bin, name, logs string, env []string, interval time.Duration) {
	t.Helper()
	ctx, log, dir := t.Context(), filepath.Join(logs, name+".log"), t.TempDir()
	done := make(chan struct{})
	var runs, failed int
	var last error
	go func() {
		defer close(done)
		for {
			runs++
			if err := runOnce(ctx, filepath.Join(bin, name), dir, log, env); err != nil && ctx.Err() == nil {
				failed, last = failed+1, err
			}
			select {
			case <-ctx.Done(): // just before the cleanups run
				return
			case <-time.After(interval):
			}
		}
	}()
	t.Cleanup(func() {
		<-done
		if t.Failed() {
			t.Logf("%s (%d of %d runs failed, the last with %v), the last lines of its log:\n%s",
				name, failed, runs, last, tail(log, 100))
		}
	})
}

// runOnce runs the binary at path to its end in dir, appending its output to log. Once ctx is
// done it ends a run still going the way stop ends a process: SIGTERM, then SIGKILL 10s later.
func runOnce(ctx context.Context, path, dir, log string, env []string) error {
	f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = env, dir, f, f
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}

// waitReady waits up to 60s for every process to answer 200 on its readiness probe.
func waitReady(t *testing.T, procs []*process, urls []string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	for i, url := range urls {
		for !answers200(client, url) {
			select {
			case <-procs[i].done:
				t.Fatalf("%s exited before it was ready: %s", procs[i].name, procs[i].exit())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s isn't ready after 60s", procs[i].name)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func answers200(client *http.Client, url string) bool {
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// stop ends every process: SIGTERM, then SIGKILL for one still running 10s later. When the test
// failed, it logs the end of each process's log.
func stop(t *testing.T, procs []*process) {
	for _, p := range procs {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, p := range procs {
		select {
		case <-p.done:
		case <-time.After(time.Until(deadline)):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}
	if !t.Failed() {
		return
	}
	for _, p := range procs {
		t.Logf("%s (%s), the last lines of its log:\n%s", p.name, p.exit(), tail(p.log, 100))
	}
}

func tail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// freePorts returns n distinct free ports. It holds every listener until all n are chosen, so the
// kernel can't hand out one port twice.
func freePorts(t *testing.T, n int) []string {
	t.Helper()
	ports := make([]string, n)
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("find a free port: %v", err)
		}
		defer func() { _ = l.Close() }()
		ports[i] = strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	}
	return ports
}

// newProject makes an org and a project with a public and a private key, in one transaction.
// The project already mints a public key, but only a key made here returns its raw value.
func (s *stack) newProject(t *testing.T) project {
	t.Helper()
	ctx := t.Context()
	tx, err := s.PG.PgW.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	w := dbwrite.New(tx)
	org, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: xid.New().String(), DisplayName: "sdk compat"})
	if err != nil {
		t.Fatalf("create the org: %v", err)
	}
	proj, err := coreprojects.CreateProjectInTx(ctx, w, org.ID, "sdk compat", "UTC")
	if err != nil {
		t.Fatalf("create the project: %v", err)
	}
	pub, err := coreprojects.CreateApiKeyInTx(ctx, w, proj.ID, coreprojects.KindPublic, "sdk compat")
	if err != nil {
		t.Fatalf("create the public key: %v", err)
	}
	prv, err := coreprojects.CreateApiKeyInTx(ctx, w, proj.ID, coreprojects.KindPrivate, "sdk compat")
	if err != nil {
		t.Fatalf("create the private key: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return project{ID: proj.ID, PublicKey: pub.RawKey, PrivateKey: prv.RawKey}
}

// Its server has profiles off, which refuses identify and nothing else.
func TestStackAcceptsAnEvent(t *testing.T) {
	st := startStack(t, "PUG_PROFILES_ENABLED=false")
	p := st.newProject(t)
	ctx := t.Context()

	identify := connect.NewRequest(sdkprofilesv1.IdentifyRequest_builder{ExternalId: proto.String("u1")}.Build())
	identify.Header().Set("x-api-key", p.PublicKey)
	if _, err := sdkprofilesv1connect.NewProfilesSDKServiceClient(http.DefaultClient, st.BaseURL).Identify(ctx, identify); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("identify with profiles off: %v, want unimplemented", err)
	}

	id := uuid.NewString()
	req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{
		eventsv1.Event_builder{
			EventId:    proto.String(id),
			Kind:       proto.String("page_view"),
			DistinctId: proto.String("u1"),
			SessionId:  proto.String(uuid.NewString()),
			OccurTime:  timestamppb.Now(),
		}.Build(),
	}}.Build())
	req.Header().Set("x-api-key", p.PublicKey)
	resp, err := eventsv1connect.NewEventsServiceClient(http.DefaultClient, st.BaseURL).BatchCreate(ctx, req)
	if err != nil {
		t.Fatalf("send the event: %v", err)
	}
	if got := resp.Msg.GetAccepted(); got != 1 {
		t.Fatalf("accepted %d, want 1: %v", got, resp.Msg)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		var n uint64
		if err := st.CH.Conn.QueryRow(ctx, `select count() from events final where project_id = ? and event_id = ?`, p.ID, id).Scan(&n); err != nil {
			t.Fatalf("count the stored event: %v", err)
		}
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("event %s isn't stored after 30s", id)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The other tests' servers have no file storage, and so no recordings service.
func TestStackTakesARecording(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	storage := testutil.SetupS3(t).Config
	st := startStack(t,
		"PUG_RECORDINGS_S3_ENDPOINT="+storage.Endpoint,
		"PUG_RECORDINGS_S3_REGION="+storage.Region,
		"PUG_RECORDINGS_S3_BUCKET="+storage.Bucket,
		"PUG_RECORDINGS_S3_ACCESS_KEY_ID="+storage.AccessKeyID,
		"PUG_RECORDINGS_S3_SECRET_ACCESS_KEY="+storage.SecretAccessKey,
		"PUG_RECORDINGS_S3_PATH_STYLE=true",
	)
	p := st.newProject(t)
	ctx := t.Context()
	if _, err := st.PG.PgW.Exec(ctx, `update projects set recording_enabled = true where id = $1`, p.ID); err != nil {
		t.Fatalf("switch recording on: %v", err)
	}

	// The way the web SDK asks.
	get, err := http.NewRequestWithContext(ctx, http.MethodGet,
		st.BaseURL+sdkrecordingsv1connect.RecordingsServiceGetRecordingSettingsProcedure+"?connect=v1&encoding=json&message=%7B%7D", nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Content-Type", "application/proto")
	get.Header.Set("x-api-key", p.PublicKey)
	get.Header.Set("Origin", "https://shop.example")
	res, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatalf("read the settings: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	var settings struct {
		Enabled bool    `json:"enabled"`
		Share   float64 `json:"share"`
	}
	if err := json.NewDecoder(res.Body).Decode(&settings); err != nil {
		t.Fatalf("read the settings: HTTP %d: %v", res.StatusCode, err)
	}
	if !settings.Enabled || settings.Share != 0.1 {
		t.Fatalf("settings = %+v, want recording on with the default share", settings)
	}

	now := time.Now()
	upload := func(key string) error {
		req := connect.NewRequest(sdkrecordingsv1.UploadRecordingChunkRequest_builder{
			SessionId:        proto.String(uuid.NewString()),
			StreamId:         proto.String(uuid.NewString()),
			SequenceNumber:   proto.Int32(0),
			DistinctId:       proto.String("u1"),
			SessionStartTime: timestamppb.New(now.Add(-time.Minute)),
			StreamStartTime:  timestamppb.New(now.Add(-time.Minute)),
			FirstEventTime:   timestamppb.New(now.Add(-time.Minute)),
			LastEventTime:    timestamppb.New(now),
			Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
			Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE.Enum(),
			Data:             []byte("gzip bytes"),
		}.Build())
		req.Header().Set("x-api-key", key)
		_, err := sdkrecordingsv1connect.NewRecordingsServiceClient(http.DefaultClient, st.BaseURL).UploadRecordingChunk(ctx, req)
		return err
	}
	if err := upload(p.PublicKey); err != nil {
		t.Errorf("upload a chunk: %v", err)
	}
	if err := upload("pub_unknown"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("upload with an unknown key: %v, want unauthenticated", err)
	}
}
