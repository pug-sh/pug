package recordings

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/cron"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type fixture struct {
	pg *testutil.TestPostgres
	ch *testutil.TestClickHouse
	js jetstream.JetStream
}

// newFixture points Run at a full deployment with one uploaded chunk waiting.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg, ch, s3, tn := testutil.SetupPostgres(t), testutil.SetupClickHouse(t), testutil.SetupS3(t), testutil.SetupNATS(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	t.Setenv("NATS_URL", tn.URL)
	for k, v := range s3.Env() {
		t.Setenv(k, v)
	}
	js := tn.JetStream(t)
	now := timestamppb.New(time.Now())
	if err := corerecordings.NewChunkPublisher(js).Publish(t.Context(), workerrecordingsv1.UploadedChunk_builder{
		ProjectId: proto.String("proj-1"), OrgId: proto.String("org-1"), DistinctId: proto.String("user-1"),
		SessionId: proto.String(uuid.NewString()), StreamId: proto.String(uuid.NewString()), SequenceNumber: proto.Int32(0),
		SessionStartTime: now, StreamStartTime: now, FirstEventTime: now, LastEventTime: now, ReceiveTime: now,
		Data: []byte("chunk"),
	}.Build()); err != nil {
		t.Fatalf("publish: %v", err)
	}
	return &fixture{pg: pg, ch: ch, js: js}
}

// wantSaved checks how many chunks are in ClickHouse and how many still wait in NATS.
func (f *fixture) wantSaved(t *testing.T, saved, waiting uint64) {
	t.Helper()
	var rows uint64
	if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM recording_chunks").Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	stream, err := f.js.Stream(t.Context(), natsdeps.RecordingsStream)
	if err != nil {
		t.Fatalf("look up the stream: %v", err)
	}
	if left := stream.CachedInfo().State.Msgs; rows != saved || left != waiting {
		t.Errorf("%d chunks saved and %d waiting, want %d and %d", rows, left, saved, waiting)
	}
}

func TestRunSavesWaitingChunks(t *testing.T) {
	f := newFixture(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	f.wantSaved(t, 1, 0)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run with nothing waiting: %v", err)
	}
}

// A deployment that schedules every job without wanting replay must not see this one fail.
func TestRunWithoutStorageDoesNothing(t *testing.T) {
	f := newFixture(t)
	for k := range (&testutil.TestS3{}).Env() {
		t.Setenv(k, "")
	}
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	f.wantSaved(t, 0, 1)
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	f := newFixture(t)
	holder, err := f.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin holder tx: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockRecordings)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run = %v, want nil while another pass holds the lock", err)
	}
	f.wantSaved(t, 0, 1)
}

// A failed run is the CronJob's only failure signal.
func TestRunFails(t *testing.T) {
	for name, env := range map[string][2]string{
		"without NATS":            {"NATS_URL", "nats://127.0.0.1:1"},
		"without ClickHouse":      {"CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default"},
		"when a batch fails":      {"PUG_RECORDINGS_S3_BUCKET", "no-such-bucket"},
		"on a batch of no bytes":  {"PUG_RECORDINGS_BATCH_MAX_BYTES", "0"},
		"on a batch of no chunks": {"PUG_RECORDINGS_BATCH_MAX_CHUNKS", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			t.Setenv(env[0], env[1])
			if err := Run(t.Context()); err == nil {
				t.Fatal("Run = nil, want an error")
			}
			f.wantSaved(t, 0, 1)
		})
	}
}
