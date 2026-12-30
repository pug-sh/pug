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
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// Only files are stored here, as after a pass that dropped the rows and failed on the files.
func TestCheckRetentionFindsTheOldestDay(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	s3 := testutil.SetupS3(t)
	pg := testutil.SetupPostgres(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	onTime, late := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	check := func(step string, wantOldest time.Time, wantOverdue bool) {
		t.Helper()
		oldest, overdue, err := checkRetention(t.Context(), s3.Store, dbread.New(pg.PgRO), now)
		if err != nil || overdue != wantOverdue || !oldest.Equal(wantOldest) {
			t.Fatalf("%s: oldest %s, overdue %t, err %v; want %s, %t", step, oldest, overdue, err, wantOldest, wantOverdue)
		}
	}
	passed := func(at time.Time) {
		t.Helper()
		if err := dbwrite.New(pg.PgW).MarkCronRun(t.Context(), dbwrite.MarkCronRunParams{
			Task: RetentionTask, LastRunAt: postgres.NewTimestamptz(at),
		}); err != nil {
			t.Fatalf("MarkCronRun: %v", err)
		}
	}

	check("no recordings", time.Time{}, false)
	s3.PutRecording(t, "proj-1", uuid.NewString(), onTime)
	check("31 days and 3 hours, which a daily pass keeps under 32", onTime, false)
	s3.PutRecording(t, "proj-1", uuid.NewString(), late)
	check("32 days and 3 hours, and no pass", late, true)
	passed(now.Add(-49 * time.Hour))
	check("the last clean pass was two days ago", late, true)
	passed(now.Add(-24 * time.Hour))
	check("yesterday's pass left it, so its org keeps longer", late, false)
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
	pg := testutil.SetupPostgres(t)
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
		Watch(ctx, s3.Store, dbread.New(pg.PgRO), js, func() time.Time { return time.Now().Add(2 * time.Hour) })
	}()
	deadline := time.Now().Add(10 * time.Second)
	for _, want := range []string{
		"recordings older than 32 days: is pug scheduler running, or pug cron retention scheduled, and does it succeed?",
		"recordings have waited over an hour to be saved: is pug scheduler running, or pug cron recordings scheduled",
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
