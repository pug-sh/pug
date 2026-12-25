package nats

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestCheckReplicaSupport(t *testing.T) {
	tests := []struct {
		name        string
		replicas    int
		clusterName string
		wantErr     bool
	}{
		{"default against a standalone server", 1, "", false},
		{"replicated against a cluster", 3, "nats", false},
		{"default against a cluster", 1, "nats", false},
		{"replicated against a standalone server", 3, "", true},
		{"blank env var against a cluster", 0, "nats", true},
		{"blank env var against a standalone server", 0, "", true},
		{"negative against a cluster", -1, "nats", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkReplicaSupport(tt.replicas, tt.clusterName)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkReplicaSupport(%d, %q) = %v, wantErr %v", tt.replicas, tt.clusterName, err, tt.wantErr)
			}
		})
	}
}

const (
	probeStreamName = "migrate-replica-probe"
	probeSubject    = "migratereplicaprobe.>"
)

// TestReplicaGuardAgainstStandalone drives the real Run against the package's
// NATS container, which is standalone — the shape the guard exists for.
func TestReplicaGuardAgainstStandalone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	tn := testutil.SetupNATS(t)
	ctx := t.Context()
	js := connect(t, tn)
	useProbeSchema(t, tn)

	// NATS_STREAM_REPLICAS unset: the default has to keep reconciling against a
	// standalone server, which is what local dev, CI and every self-host are.
	if err := Run(ctx); err != nil {
		t.Fatalf("run at the default replica count: %v", err)
	}
	if got := probeReplicas(ctx, t, js); got != 1 {
		t.Fatalf("probe stream replicas = %d after the default run, want 1", got)
	}

	t.Setenv("NATS_STREAM_REPLICAS", "3")

	err := Run(ctx)
	if err == nil {
		t.Fatal("expected Run to refuse replicas > 1 against a standalone server")
	}
	for _, want := range []string{"NATS_STREAM_REPLICAS", "3", "cluster"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	// The assertion the guard actually buys: a standalone server accepts an R3
	// update of an existing R1 stream and only fails at its next restart, so
	// without the pre-flight the stream would read back as 3 here.
	if got := probeReplicas(ctx, t, js); got != 1 {
		t.Fatalf("probe stream replicas = %d after the refused run, want 1", got)
	}
}

// TestRemovedStreams pins what the migrate deletes: a stream removed_streams names, once it
// holds no messages. SetupNATS's streams, which the probe schema doesn't name, must all stay.
func TestRemovedStreams(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	tn := testutil.SetupNATS(t)
	js := connect(t, tn)
	unlisted := streamNames(ctx, t, js)

	// The empty one holds the probe stream's subjects, so the probe needs it gone first.
	for name, subject := range map[string]string{"empty": probeSubject, "holding": "holding.>"} {
		if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: []string{subject}, Storage: jetstream.MemoryStorage}); err != nil {
			t.Fatalf("create stream %s: %v", name, err)
		}
	}
	if _, err := js.Publish(ctx, "holding.message", nil); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// "empty" goes last, so neither a missing nor a kept stream may stop the run before it.
	useProbeSchema(t, tn, "never-created", "holding", "empty")

	if err := Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}
	wantStreams(ctx, t, js, append(slices.Clone(unlisted), probeStreamName, "holding"))

	// As if its messages had expired.
	holding, err := js.Stream(ctx, "holding")
	if err != nil {
		t.Fatalf("get stream: %v", err)
	}
	if err := holding.Purge(ctx); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if err := Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}
	wantStreams(ctx, t, js, append(slices.Clone(unlisted), probeStreamName))
}

func TestRemovedStreamStillDeclared(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	tn := testutil.SetupNATS(t)
	js := connect(t, tn)
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: probeStreamName, Subjects: []string{probeSubject}, Storage: jetstream.MemoryStorage}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
	before := streamNames(ctx, t, js)
	useProbeSchema(t, tn, probeStreamName)

	if err := Run(ctx); err == nil || !strings.Contains(err.Error(), probeStreamName) {
		t.Fatalf("Run = %v, want a refusal naming %s", err, probeStreamName)
	}
	wantStreams(ctx, t, js, before)
}

// A deployment gives uploaded recordings the disk it can spare, and no other stream's
// limit moves with it.
func TestRecordingsMaxBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	tn := testutil.SetupNATS(t)
	js := connect(t, tn)
	useProbeSchema(t, tn)
	schema := `streams:
  - {name: "recordings", subjects: ["recordings.chunks.>"], max_consumers: -1, max_msgs: -1, max_bytes: 1000, storage: "memory"}
  - {name: "` + probeStreamName + `", subjects: ["` + probeSubject + `"], max_consumers: -1, max_msgs: -1, max_bytes: 1000, storage: "memory"}
`
	if err := os.WriteFile(os.Getenv("NATS_STREAMS_CONFIG"), []byte(schema), 0o600); err != nil {
		t.Fatalf("write streams fixture: %v", err)
	}

	for _, tc := range []struct {
		set  string
		want int64
	}{{"", 1000}, {"5000", 5000}} {
		t.Setenv("NATS_RECORDINGS_MAX_BYTES", tc.set)
		if err := Run(ctx); err != nil {
			t.Fatalf("NATS_RECORDINGS_MAX_BYTES=%q: %v", tc.set, err)
		}
		for name, want := range map[string]int64{"recordings": tc.want, probeStreamName: 1000} {
			stream, err := js.Stream(ctx, name)
			if err != nil {
				t.Fatalf("get stream %s: %v", name, err)
			}
			if got := stream.CachedInfo().Config.MaxBytes; got != want {
				t.Errorf("NATS_RECORDINGS_MAX_BYTES=%q: %s takes %d bytes, want %d", tc.set, name, got, want)
			}
		}
	}
}

// useProbeSchema points Run at a one-stream schema with the given removed_streams. It cannot
// use schema/nats/streams.yaml: SetupNATS has already created those streams on memory
// storage, and JetStream refuses to change a stream's storage type.
func useProbeSchema(t *testing.T, tn *testutil.TestNATS, removed ...string) {
	t.Helper()

	dir := t.TempDir()
	streams := `streams:
  - name: "` + probeStreamName + `"
    subjects: ["` + probeSubject + `"]
    description: "Replica guard probe"
    retention_policy: "limits"
    max_consumers: -1
    max_msgs: -1
    max_bytes: 1048576
    max_age: 1h
    storage: "memory"
removed_streams: [` + strings.Join(removed, ", ") + `]
`
	if err := os.WriteFile(filepath.Join(dir, "streams.yaml"), []byte(streams), 0o600); err != nil {
		t.Fatalf("write streams fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "consumers.yaml"), []byte("consumers: []\n"), 0o600); err != nil {
		t.Fatalf("write consumers fixture: %v", err)
	}

	t.Setenv("NATS_URL", tn.URL)
	t.Setenv("NATS_STREAMS_CONFIG", filepath.Join(dir, "streams.yaml"))
	t.Setenv("NATS_CONSUMERS_CONFIG", filepath.Join(dir, "consumers.yaml"))
}

func connect(t *testing.T, tn *testutil.TestNATS) jetstream.JetStream {
	t.Helper()

	nc, err := natsgo.Connect(tn.URL)
	if err != nil {
		t.Fatalf("connect to nats: %v", err)
	}
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("create jetstream: %v", err)
	}

	return js
}

func streamNames(ctx context.Context, t *testing.T, js jetstream.JetStream) []string {
	t.Helper()

	lister := js.StreamNames(ctx)
	var names []string
	for name := range lister.Name() {
		names = append(names, name)
	}
	if err := lister.Err(); err != nil {
		t.Fatalf("list streams: %v", err)
	}

	return names
}

func wantStreams(ctx context.Context, t *testing.T, js jetstream.JetStream, want []string) {
	t.Helper()

	got := streamNames(ctx, t, js)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("streams = %v, want %v", got, want)
	}
}

func probeReplicas(ctx context.Context, t *testing.T, js jetstream.JetStream) int {
	t.Helper()

	stream, err := js.Stream(ctx, probeStreamName)
	if err != nil {
		t.Fatalf("get stream %s: %v", probeStreamName, err)
	}

	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}

	return info.Config.Replicas
}
