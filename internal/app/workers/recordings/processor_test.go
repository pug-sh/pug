package recordings

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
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
		Seq:              proto.Uint32(0),
		DistinctId:       proto.String("user-1"),
		SessionStartedAt: timestamppb.New(start.In(time.FixedZone("IST", 5*3600+1800))),
		StreamStartedAt:  timestamppb.New(start),
		FirstEventAt:     timestamppb.New(start),
		LastEventAt:      timestamppb.New(start.Add(10 * time.Second)),
		PageUrl:          proto.String("https://shop.example/"),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_RAGE_CLICK.Enum(),
		RageClicks:       proto.Uint32(4),
		Bytes:            proto.Int64(2048),
		Counted:          proto.Bool(true),
		Bot:              proto.Bool(true),
		ReceivedAt:       timestamppb.New(start.Add(time.Minute)),
	}.Build()
}

func TestProcessMessageInsertsOneRow(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	data, err := proto.Marshal(indexedChunk())
	require.NoError(t, err)

	require.NoError(t, NewProcessor(ch.Conn).ProcessMessage(ctx, data))

	var (
		day               time.Time
		platform, trigger string
		rage, bytes       uint32
		counted, bot      uint8
	)
	require.NoError(t, ch.Conn.QueryRow(ctx,
		`SELECT session_day, platform, trigger, rage_clicks, bytes, counted, bot FROM recording_chunks FINAL WHERE session_id = ?`,
		sessionID).Scan(&day, &platform, &trigger, &rage, &bytes, &counted, &bot))
	require.Equal(t, "2026-12-07", day.Format(time.DateOnly))
	require.Equal(t, "web", platform)
	require.Equal(t, "rage_click", trigger)
	require.Equal(t, uint32(4), rage)
	require.Equal(t, uint32(2048), bytes)
	require.Equal(t, uint8(1), counted)
	require.Equal(t, uint8(1), bot)
}

type fakeChConn struct{ driver.Conn }

func TestProcessMessageGarbageIsPermanent(t *testing.T) {
	err := NewProcessor(&fakeChConn{}).ProcessMessage(context.Background(), []byte{0xff, 0xff})
	require.Error(t, err)
	require.True(t, natsworker.IsPermanentError(err))
}

func TestProcessMessageWithoutSessionStartIsPermanent(t *testing.T) {
	rec := indexedChunk()
	rec.ClearSessionStartedAt()
	data, err := proto.Marshal(rec)
	require.NoError(t, err)
	err = NewProcessor(&fakeChConn{}).ProcessMessage(context.Background(), data)
	require.Error(t, err)
	require.True(t, natsworker.IsPermanentError(err))
}
