package retention_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

var recordingsNow = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

// seedRecordingDay indexes and stores one counted chunk of a session that started
// daysAgo days before recordingsNow, and returns its object key.
func (f *fixture) seedRecordingDay(t *testing.T, store recordings.Store, daysAgo int) string {
	t.Helper()
	at := recordingsNow.AddDate(0, 0, -daysAgo)
	session, stream := uuid.NewString(), uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: "proj-1", OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: stream, DistinctID: "user-1",
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	key := recordings.ChunkKey(at, "proj-1", session, stream, 0)
	if store != nil {
		if err := store.Put(t.Context(), key, []byte("chunk")); err != nil {
			t.Fatalf("put chunk: %v", err)
		}
	}
	return key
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
	store := testutil.SetupS3(t).Store
	gone := f.seedRecordingDay(t, store, 31)
	edge := f.seedRecordingDay(t, store, 30)
	kept := f.seedRecordingDay(t, store, 29)

	pass(t, f.service(t, billing.Config{}, false).WithRecordings(store), recordingsNow)

	want := []string{"2026-11-08", "2026-11-09"}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		if got := f.recordingDays(t, table); !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
	if _, err := store.Get(t.Context(), gone); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("the 31-day-old chunk: Get err = %v, want ErrNotFound", err)
	}
	for _, key := range []string{edge, kept} {
		if _, err := store.Get(t.Context(), key); err != nil {
			t.Errorf("chunk %s: %v, want kept", key, err)
		}
	}
}

// A server without file storage still has the index to expire.
func TestRecordingsDeletedWithoutAStore(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	f.seedRecordingDay(t, nil, 31)
	f.seedRecordingDay(t, nil, 29)

	pass(t, f.service(t, billing.Config{}, false), recordingsNow)

	if got, want := f.recordingDays(t, "recording_chunks"), []string{"2026-11-09"}; !slices.Equal(got, want) {
		t.Errorf("recording_chunks days = %v, want %v", got, want)
	}
}
