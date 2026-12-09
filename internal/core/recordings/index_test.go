package recordings_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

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

// The counted row wins though the uncounted retry was received later, in either
// order the two arrive in.
func TestCountedRowWinsWhateverArrivalOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	counted, retry := chunk("s1", "t1", 3), chunk("s1", "t1", 3)
	counted.Counted, retry.Counted = 1, 0
	retry.ReceivedAt = counted.ReceivedAt.Add(5 * time.Minute)
	for _, tc := range []struct {
		name  string
		order []recordings.ChunkRow
	}{
		{"counted first", []recordings.ChunkRow{counted, retry}},
		{"retry first", []recordings.ChunkRow{retry, counted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			for _, row := range tc.order {
				if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{row}); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			var got uint8
			if err := ch.Conn.QueryRow(ctx,
				`SELECT counted FROM recording_chunks FINAL WHERE session_id = ? AND stream_id = ? AND seq = 3`,
				uid("s1"), uid("t1")).Scan(&got); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != 1 {
				t.Fatalf("counted = %d, want 1", got)
			}
		})
	}
}

func TestReinsertedChunkDoesNotDoubleSessionSums(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	c := chunk("s1", "t1", 0)
	c.RageClicks, c.DeadClicks, c.Counted = 2, 1, 1
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{c}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// re-sent past the NATS window
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{c}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sum, ok, err := recordings.ReadSessionSummary(ctx, ch.Conn, "proj1", uid("s1"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("want true: ok")
	}
	if got, want := sum.RageClicks, int32(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := sum.DeadClicks, int32(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !sum.Counted {
		t.Fatalf("want true: sum.Counted")
	}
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
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{first, second}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var keys uint64
	if err := ch.Conn.QueryRow(ctx,
		`SELECT count() FROM (SELECT 1 FROM recording_sessions WHERE session_id = ? GROUP BY project_id, session_day, session_id)`,
		uid("s1")).Scan(&keys); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := keys, uint64(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	sum, ok, err := recordings.ReadSessionSummary(ctx, ch.Conn, "proj1", uid("s1"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("want true: ok")
	}
	if got, want := sum.Streams, int32(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := sum.RageClicks, int32(3); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// 23:58 to 00:04
	if got, want := sum.LastAt.Sub(sum.FirstAt), 6*time.Minute; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := sum.FirstPage, "https://shop.example/"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// has_recording keeps to its project: a session counted under the same id in
// another project is not this one's.
func TestCountedSessionsKeepToTheProject(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	mine, theirs := chunk("s1", "t1", 0), chunk("s2", "t1", 0)
	mine.Counted = 1
	theirs.ProjectID, theirs.Counted = "proj2", 1
	// proj2 also counts s1, so only the project scope keeps s1 out of proj2's answer.
	theirsToo := chunk("s1", "t1", 0)
	theirsToo.ProjectID, theirsToo.Counted = "proj2", 1
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{mine, theirs, theirsToo}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := recordings.CountedSessions(ctx, ch.Conn, "proj1", []string{uid("s1"), uid("s2")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := map[string]bool{uid("s1"): true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("proj1's counted sessions = %v, want %v", got, want)
	}
}
