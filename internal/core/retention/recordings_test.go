package retention_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

var recordingsNow = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

// seedRecordingDay saves one counted chunk of a session that started daysAgo days
// before recordingsNow, and returns its file's key.
func (f *fixture) seedRecordingDay(t *testing.T, s3 *testutil.TestS3, daysAgo int) string {
	t.Helper()
	at := recordingsNow.AddDate(0, 0, -daysAgo)
	session := uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: "proj-1", OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: uuid.NewString(), DistinctID: "user-1",
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	return s3.PutRecording(t, "proj-1", session, at)
}

// recordingDays lists the session days a recordings table still holds rows for.
func (f *fixture) recordingDays(t *testing.T, table string) []string {
	t.Helper()
	var days []string
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT arraySort(groupUniqArray(toString(session_day))) FROM "+table).Scan(&days); err != nil {
		t.Fatalf("read %s days: %v", table, err)
	}
	return days
}

// Recordings go after 30 days on every deployment: the retention switch guards
// event history, which a customer may count on keeping, and replay promises 30
// days of something far more sensitive.
func TestRecordingsDeletedAt30DaysWhateverTheSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	gone := f.seedRecordingDay(t, s3, 31)
	edge := f.seedRecordingDay(t, s3, 30)
	kept := f.seedRecordingDay(t, s3, 29)

	pass(t, f.service(t, billing.Config{}, false).WithRecordings(s3.Store), recordingsNow)

	want := []string{"2026-11-08", "2026-11-09"}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		if got := f.recordingDays(t, table); !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
	if s3.Has(t, gone) {
		t.Error("the 31-day-old file is still there")
	}
	for _, key := range []string{edge, kept} {
		if !s3.Has(t, key) {
			t.Errorf("%s went, want kept", key)
		}
	}
}

// brokenDay fails the delete of one day's files.
type brokenDay struct {
	recordings.Store
	day s3store.Prefix
}

func (s brokenDay) DeletePrefix(ctx context.Context, p s3store.Prefix) (int, error) {
	if p == s.day {
		return 0, errors.New("storage is down")
	}
	return s.Store.DeletePrefix(ctx, p)
}

// The rows are gone by then, so nothing but the failed pass says that files outlived their 30 days.
// The days after the failed one still go.
func TestAFailedFileDeleteFailsThePass(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	left, gone := f.seedRecordingDay(t, s3, 32), f.seedRecordingDay(t, s3, 31)
	day, err := s3store.DayPrefix(recordingsNow.AddDate(0, 0, -32))
	if err != nil {
		t.Fatalf("DayPrefix: %v", err)
	}
	svc := f.service(t, billing.Config{}, false)

	if err := svc.WithRecordings(brokenDay{s3.Store, day}).Pass(t.Context(), recordingsNow); err == nil {
		t.Fatal("the delete failed, and the pass did not")
	}
	if s3.Has(t, gone) {
		t.Error("the day after the failed one kept its file")
	}

	pass(t, svc.WithRecordings(s3.Store), recordingsNow)
	if s3.Has(t, left) {
		t.Error("the next pass left the file")
	}
}

// timedStore notes when a pass's time for file storage ends.
type timedStore struct {
	recordings.Store
	ends time.Time
}

func (s *timedStore) ListDays(ctx context.Context) ([]time.Time, error) {
	s.ends, _ = ctx.Deadline()
	return s.Store.ListDays(ctx)
}

// Storage that hangs takes only part of the pass, so the orgs' deletes still get their time.
func TestFileStorageLeavesTheOrgsTheirTime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	store := &timedStore{Store: testutil.SetupS3(t).Store}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()

	if err := f.service(t, billing.Config{}, false).WithRecordings(store).Pass(ctx, recordingsNow); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	ends, _ := ctx.Deadline()
	if left := ends.Sub(store.ends); store.ends.IsZero() || left < 15*time.Minute {
		t.Errorf("file storage may take until %s, which leaves the orgs %s of 30 minutes", store.ends, left)
	}
}

// Without file storage a due recording fails the pass and keeps its rows: dropped,
// nothing would say that its file is still there. The orgs' own deletes still run.
func TestRecordingsWithoutAStoreFailThePassOnceDue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	svc := f.service(t, billing.Config{}, false)

	f.seedRecordingDay(t, s3, 29)
	pass(t, svc, recordingsNow)

	f.seedRecordingDay(t, s3, 31)
	org := f.org(t, 90)
	if err := svc.Pass(t.Context(), recordingsNow); err == nil || !strings.Contains(err.Error(), "file storage") {
		t.Fatalf("Pass = %v, want an error naming the missing file storage", err)
	}
	if got := f.state(t, org).pendingDays; got != 90 {
		t.Errorf("the org's pending length is %d days, want 90: the pass skipped it", got)
	}
	want := []string{"2026-11-07", "2026-11-09"}
	for _, table := range recordings.SessionTables {
		if got := f.recordingDays(t, table); !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
}
