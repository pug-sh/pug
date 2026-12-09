package recordings

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/s3store"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var sessionID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("s1")).String()

func indexedChunk() *workerrecordingsv1.ChunkIndexed {
	// 23:00 in UTC on Dec 7 is already Dec 8 in India; the row's day must be Dec 7.
	start := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	return workerrecordingsv1.ChunkIndexed_builder{
		ProjectId:        proto.String("proj1"),
		OrgId:            proto.String("org1"),
		SessionId:        proto.String(sessionID),
		StreamId:         proto.String(uuid.NewSHA1(uuid.NameSpaceOID, []byte("t1")).String()),
		SequenceNumber:   proto.Int32(0),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(start.In(time.FixedZone("IST", 5*3600+1800))),
		StreamStartTime:  timestamppb.New(start),
		FirstEventTime:   timestamppb.New(start),
		LastEventTime:    timestamppb.New(start.Add(10 * time.Second)),
		PageUrl:          proto.String("https://shop.example/"),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_RAGE_CLICK.Enum(),
		RageClickCount:   proto.Int32(4),
		SizeBytes:        proto.Int64(2048),
		Counted:          proto.Bool(true),
		Bot:              proto.Bool(true),
		ReceiveTime:      timestamppb.New(start.Add(time.Minute)),
	}.Build()
}

func TestProcessMessageInsertsOneRow(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	data, err := proto.Marshal(indexedChunk())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := NewProcessor(ch.Conn, nil, dbread.New(testutil.SetupPostgres(t).PgW)).ProcessMessage(ctx, data); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var (
		day               time.Time
		platform, trigger string
		rage, bytes       uint32
		counted, bot      uint8
	)
	if err := ch.Conn.QueryRow(ctx,
		`SELECT session_day, platform, trigger, rage_clicks, bytes, counted, bot FROM recording_chunks FINAL WHERE session_id = ?`,
		sessionID).Scan(&day, &platform, &trigger, &rage, &bytes, &counted, &bot); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := day.Format(time.DateOnly), "2026-12-07"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := platform, "web"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := trigger, "rage_click"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := rage, uint32(4); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := bytes, uint32(2048); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := counted, uint8(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := bot, uint8(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

type fakeChConn struct{ driver.Conn }

func TestProcessMessageGarbageIsPermanent(t *testing.T) {
	err := NewProcessor(&fakeChConn{}, nil, nil).ProcessMessage(context.Background(), []byte{0xff, 0xff})
	if err == nil {
		t.Fatalf("expected an error, got nil")
	}
	if !natsworker.IsPermanentError(err) {
		t.Fatalf("want true: natsworker.IsPermanentError(err)")
	}
}

// downConn fails every insert as a ClickHouse outage would: a retryable error.
type downConn struct{ driver.Conn }

func (downConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return nil, errors.New("clickhouse is down")
}

// A record missing what its row needs is permanent: an empty org hides the chunk
// from the org limit's rebuild, and a missing time would store 1970.
func TestProcessMessageMissingAFieldIsPermanent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(*workerrecordingsv1.ChunkIndexed)
	}{
		{"session_start_time", (*workerrecordingsv1.ChunkIndexed).ClearSessionStartTime},
		{"org_id", (*workerrecordingsv1.ChunkIndexed).ClearOrgId},
		{"stream_start_time", (*workerrecordingsv1.ChunkIndexed).ClearStreamStartTime},
		{"first_event_time", (*workerrecordingsv1.ChunkIndexed).ClearFirstEventTime},
		{"last_event_time", (*workerrecordingsv1.ChunkIndexed).ClearLastEventTime},
		{"receive_time", (*workerrecordingsv1.ChunkIndexed).ClearReceiveTime},
		// The wire's int32s can be negative where the table's UInt32s can't.
		{"negative sequence number", func(r *workerrecordingsv1.ChunkIndexed) { r.SetSequenceNumber(-1) }},
		{"negative rage_click_count", func(r *workerrecordingsv1.ChunkIndexed) { r.SetRageClickCount(-1) }},
		{"negative dead_click_count", func(r *workerrecordingsv1.ChunkIndexed) { r.SetDeadClickCount(-1) }},
		{"negative size_bytes", func(r *workerrecordingsv1.ChunkIndexed) { r.SetSizeBytes(-1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := indexedChunk()
			tc.clear(rec)
			data, err := proto.Marshal(rec)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			err = NewProcessor(downConn{}, nil, nil).ProcessMessage(context.Background(), data)
			if !natsworker.IsPermanentError(err) {
				t.Fatalf("error %v, want a permanent one", err)
			}
		})
	}
}

// An insert that fails is retried: the record itself is fine.
func TestProcessMessageFailedInsertIsRetried(t *testing.T) {
	data, err := proto.Marshal(indexedChunk())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	err = NewProcessor(downConn{}, nil, nil).ProcessMessage(context.Background(), data)
	if err == nil || natsworker.IsPermanentError(err) {
		t.Fatalf("error %v, want a retryable one", err)
	}
}

// The worker hands the processor its store, and no store at all when none is
// configured, never a nil pointer inside the interface.
func TestNewProcessorPassesTheStore(t *testing.T) {
	if p := newProcessor(context.Background(), nil, nil, nil); p.store != nil {
		t.Fatalf("store = %#v, want nil without storage", p.store)
	}
	store := &s3store.Store{}
	if p := newProcessor(context.Background(), nil, nil, store); p.store != store {
		t.Fatalf("store = %#v, want the configured one", p.store)
	}
}
