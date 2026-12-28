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

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

// Only files are stored here, as after a pass that dropped the rows and failed on the files.
func TestCheckRetentionFindsTheOldestDay(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	s3 := testutil.SetupS3(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	onTime, late := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)

	if _, overdue, err := checkRetention(t.Context(), s3.Store, now); err != nil || overdue {
		t.Fatalf("no recordings: overdue %t, err %v; want neither", overdue, err)
	}
	// 31 days and 3 hours old: a daily pass keeps the oldest day under 32.
	s3.PutRecording(t, "proj-1", uuid.NewString(), onTime)
	if oldest, overdue, err := checkRetention(t.Context(), s3.Store, now); err != nil || overdue {
		t.Fatalf("oldest %s: overdue %t, err %v; want on time", oldest, overdue, err)
	}
	// 32 days and 3 hours old: a pass was missed, or failed.
	s3.PutRecording(t, "proj-1", uuid.NewString(), late)
	oldest, overdue, err := checkRetention(t.Context(), s3.Store, now)
	if err != nil || !overdue || !oldest.Equal(late) {
		t.Fatalf("oldest %s, overdue %t, err %v; want 2026-11-06 overdue", oldest, overdue, err)
	}
	// The next pass deletes the files, and the day goes with them.
	day, err := s3store.DayPrefix(late)
	if err != nil {
		t.Fatalf("DayPrefix: %v", err)
	}
	if _, err := s3.Store.DeletePrefix(t.Context(), day); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if oldest, overdue, err := checkRetention(t.Context(), s3.Store, now); err != nil || overdue || !oldest.Equal(onTime) {
		t.Fatalf("after the delete: oldest %s, overdue %t, err %v; want 2026-11-07 on time", oldest, overdue, err)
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

// A server with storage watches for a job nobody scheduled: without retention's,
// recordings outlive the 30 days replay promises, and without the saver's, NATS
// fills up and refuses new ones.
func TestWatchReportsAJobThatDoesNotRun(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	s3 := testutil.SetupS3(t)
	js := testutil.SetupNATS(t).JetStream(t)
	if _, err := js.Publish(t.Context(), natsdeps.RecordingsChunksSubject+".0", []byte("chunk")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	s3.PutRecording(t, "proj-1", uuid.NewString(), time.Now().AddDate(0, 0, -40))

	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	watchWaiting(t.Context(), js, time.Now().Add(50*time.Minute))
	if logs.String() != "" {
		t.Fatalf("a chunk waiting 50 minutes was reported:\n%s", logs.String())
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, s3.Store, js, func() time.Time { return time.Now().Add(2 * time.Hour) })
	}()
	deadline := time.Now().Add(10 * time.Second)
	for _, want := range []string{
		"recordings older than 32 days: is pug cron retention scheduled, and does it succeed?",
		"recordings have waited over an hour to be saved: is pug cron recordings scheduled",
	} {
		for !strings.Contains(logs.String(), want) {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("no %q; logs:\n%s", want, logs.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return after its context ended")
	}
}
