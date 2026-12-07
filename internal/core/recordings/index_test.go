package recordings_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// uid turns a short test name into a stable UUID, so tests read as "s1", "t1".
func uid(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func chunkAt(session, stream string, seq uint32, sessionStart time.Time) recordings.ChunkRow {
	return recordings.ChunkRow{
		ProjectID:        "proj1",
		OrgID:            "org1",
		SessionDay:       sessionStart.UTC().Truncate(24 * time.Hour),
		SessionID:        uid(session),
		StreamID:         uid(stream),
		Seq:              seq,
		DistinctID:       "user-1",
		SessionStartedAt: sessionStart,
		StreamStartedAt:  sessionStart,
		FirstEventAt:     sessionStart.Add(time.Duration(seq) * 10 * time.Second),
		LastEventAt:      sessionStart.Add(time.Duration(seq+1) * 10 * time.Second),
		PageURL:          "https://shop.example/",
		Platform:         "web",
		Trigger:          "share",
		Bytes:            100,
		SDKVersion:       "0.2.0",
		ReceivedAt:       sessionStart.Add(time.Minute),
	}
}

func chunk(session, stream string, seq uint32) recordings.ChunkRow {
	return chunkAt(session, stream, seq, time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
}

func TestCountedRowWinsWhateverArrivalOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	counted, retry := chunk("s1", "t1", 3), chunk("s1", "t1", 3)
	counted.Counted, retry.Counted = 1, 0
	retry.ReceivedAt = counted.ReceivedAt.Add(5 * time.Minute) // later, and uncounted
	require.NoError(t, recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{counted}))
	require.NoError(t, recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{retry}))

	var got uint8
	require.NoError(t, ch.Conn.QueryRow(ctx,
		`SELECT counted FROM recording_chunks FINAL WHERE session_id = ? AND stream_id = ? AND seq = 3`,
		uid("s1"), uid("t1")).Scan(&got))
	require.Equal(t, uint8(1), got)
}

func TestReinsertedChunkDoesNotDoubleSessionSums(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	c := chunk("s1", "t1", 0)
	c.RageClicks, c.DeadClicks, c.Counted = 2, 1, 1
	require.NoError(t, recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{c}))
	require.NoError(t, recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{c})) // re-sent past the NATS window

	sum, ok, err := recordings.ReadSessionSummary(ctx, ch.Conn, "proj1", uid("s1"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int32(2), sum.RageClicks)
	require.Equal(t, int32(1), sum.DeadClicks)
	require.True(t, sum.Counted)
}

func TestSessionCrossingMidnightIsOneRow(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	start := time.Date(2026, 12, 7, 23, 58, 0, 0, time.UTC)
	first := chunkAt("s1", "t1", 0, start)
	second := chunkAt("s1", "t2", 0, start) // a second page, loaded after midnight
	second.StreamStartedAt = start.Add(5 * time.Minute)
	second.FirstEventAt = start.Add(5 * time.Minute)
	second.LastEventAt = start.Add(6 * time.Minute)
	first.RageClicks, second.RageClicks = 1, 2
	require.NoError(t, recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{first, second}))

	var keys uint64
	require.NoError(t, ch.Conn.QueryRow(ctx,
		`SELECT count() FROM (SELECT 1 FROM recording_sessions WHERE session_id = ? GROUP BY project_id, session_day, session_id)`,
		uid("s1")).Scan(&keys))
	require.Equal(t, uint64(1), keys)

	sum, ok, err := recordings.ReadSessionSummary(ctx, ch.Conn, "proj1", uid("s1"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int32(2), sum.Streams)
	require.Equal(t, int32(3), sum.RageClicks)
	require.Equal(t, 6*time.Minute, sum.LastAt.Sub(sum.FirstAt)) // 23:58 to 00:04
	require.Equal(t, "https://shop.example/", sum.FirstPage)
}
