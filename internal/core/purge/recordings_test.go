package purge_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

// putChunk stores one recording object of a new session of projectID that
// started at, and returns its key.
func putChunk(t *testing.T, store recordings.Store, projectID string, at time.Time) string {
	t.Helper()
	key := recordings.ChunkKey(at, projectID, uuid.NewString(), uuid.NewString(), 0)
	if err := store.Put(t.Context(), key, []byte("chunk")); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
	return key
}

// The project's objects go on every stored day, retention's 30 included or not,
// and the deletion finishes only once a pass finds none left to delete.
func TestPurgeDeletesTheProjectsRecordingObjectsOnEveryDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	store := testutil.SetupS3(t).Store
	f.svc = f.svc.WithRecordings(store)
	doomed := f.seedProject(t, "Doomed")
	other := f.seedProject(t, "Other")
	doomedKeys := []string{
		putChunk(t, store, doomed, requestedAt.AddDate(0, 0, -45)),
		putChunk(t, store, doomed, requestedAt.AddDate(0, 0, -2)),
	}
	otherKey := putChunk(t, store, other, requestedAt.AddDate(0, 0, -2))
	f.delete(t, doomed, requestedAt)

	start := requestedAt.Add(time.Hour)
	f.pass(t, start)
	waitForDeletes(t, f.ch)
	refreshProfileKeys(t, f.ch)
	f.pass(t, start.Add(5*time.Minute))
	for _, key := range doomedKeys {
		if _, err := store.Get(t.Context(), key); !errors.Is(err, s3store.ErrNotFound) {
			t.Errorf("%s: Get err = %v, want ErrNotFound", key, err)
		}
	}
	// It deleted objects, so it waits a pass for any still on their way.
	if d := f.deletion(t, doomed); d.Status == "done" {
		t.Fatalf("status done in the pass that deleted objects; want it to wait")
	}
	late := putChunk(t, store, doomed, requestedAt)
	f.pass(t, start.Add(10*time.Minute))
	if _, err := store.Get(t.Context(), late); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("late chunk: Get err = %v, want ErrNotFound", err)
	}
	if d := f.deletion(t, doomed); d.Status == "done" {
		t.Fatalf("status done in a pass that deleted a late object; want it to wait")
	}
	f.pass(t, start.Add(15*time.Minute))
	if d := f.deletion(t, doomed); d.Status != "done" {
		t.Fatalf("status %q, want done once a pass deletes nothing", d.Status)
	}
	if _, err := store.Get(t.Context(), otherKey); err != nil {
		t.Errorf("the other project's chunk: %v, want kept", err)
	}
}
