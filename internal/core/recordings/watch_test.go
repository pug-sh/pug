package recordings

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/testutil"
)

func seedDay(t *testing.T, ch *testutil.TestClickHouse, day time.Time) {
	t.Helper()
	if err := InsertChunks(t.Context(), ch.Conn, []ChunkRow{{
		ProjectID: "proj-1", OrgID: "org-1", SessionDay: day, SessionID: uuid.NewString(), StreamID: uuid.NewString(),
		DistinctID: "user-1", SessionStartedAt: day, StreamStartedAt: day, FirstEventAt: day, LastEventAt: day,
		Platform: "web", Trigger: "share", ReceivedAt: day,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
}

func TestCheckRetentionFindsTheOldestDay(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	ch := testutil.SetupClickHouse(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	if _, overdue, err := checkRetention(t.Context(), ch.Conn, now); err != nil || overdue {
		t.Fatalf("no recordings: overdue %t, err %v; want neither", overdue, err)
	}
	// 31 days and 3 hours old: a daily pass keeps the oldest day under 32.
	seedDay(t, ch, time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
	if oldest, overdue, err := checkRetention(t.Context(), ch.Conn, now); err != nil || overdue {
		t.Fatalf("oldest %s: overdue %t, err %v; want on time", oldest, overdue, err)
	}
	// 32 days and 3 hours old: a pass was missed.
	seedDay(t, ch, time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	oldest, overdue, err := checkRetention(t.Context(), ch.Conn, now)
	if err != nil || !overdue || !oldest.Equal(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("oldest %s, overdue %t, err %v; want 2026-11-06 overdue", oldest, overdue, err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A server with storage watches for a retention cron nobody scheduled, since
// recordings would then outlive the 30 days replay promises.
func TestWatchWarnsWhenOldestDayOverdue(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	ch := testutil.SetupClickHouse(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	seedDay(t, ch, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))

	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		WatchRetention(ctx, ch.Conn, func() time.Time { return now })
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "recordings older than 32 days: is pug cron retention scheduled?") {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no warning; logs:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WatchRetention did not return after its context ended")
	}
}
