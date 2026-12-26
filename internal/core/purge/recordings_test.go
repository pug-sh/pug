package purge_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/purge"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/testutil"
)

// The project's objects go on every stored day, retention's 30 included or not,
// and the deletion finishes only once a pass finds none left to delete.
func TestPurgeDeletesTheProjectsRecordingObjectsOnEveryDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	f.svc = f.svc.WithRecordings(s3.Store)
	doomed := f.seedProject(t, "Doomed")
	other := f.seedProject(t, "Other")
	doomedKeys := []string{
		s3.PutRecording(t, doomed, uuid.NewString(), requestedAt.AddDate(0, 0, -45)),
		s3.PutRecording(t, doomed, uuid.NewString(), requestedAt.AddDate(0, 0, -2)),
	}
	otherKey := s3.PutRecording(t, other, uuid.NewString(), requestedAt.AddDate(0, 0, -2))
	f.delete(t, doomed, requestedAt)

	start := requestedAt.Add(time.Hour)
	f.pass(t, start)
	waitForDeletes(t, f.ch)
	refreshProfileKeys(t, f.ch)
	f.pass(t, start.Add(5*time.Minute))
	for _, key := range doomedKeys {
		if s3.Has(t, key) {
			t.Errorf("%s is still there", key)
		}
	}
	// It deleted objects, so it waits a pass for any still on their way.
	if d := f.deletion(t, doomed); d.Status == "done" {
		t.Fatalf("status done in the pass that deleted objects; want it to wait")
	}
	late := s3.PutRecording(t, doomed, uuid.NewString(), requestedAt)
	f.pass(t, start.Add(10*time.Minute))
	if s3.Has(t, late) {
		t.Error("the late file is still there")
	}
	if d := f.deletion(t, doomed); d.Status == "done" {
		t.Fatalf("status done in a pass that deleted a late object; want it to wait")
	}
	f.pass(t, start.Add(15*time.Minute))
	if d := f.deletion(t, doomed); d.Status != "done" {
		t.Fatalf("status %q, want done once a pass deletes nothing", d.Status)
	}
	if !s3.Has(t, otherKey) {
		t.Error("the other project's file went")
	}
}

// saveChunk saves one chunk of a new session of projectID, its row and its file.
func saveChunk(t *testing.T, f *fixture, s3 *testutil.TestS3, projectID string, at time.Time) string {
	t.Helper()
	session := uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: uuid.NewString(), DistinctID: "visitor",
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	return s3.PutRecording(t, projectID, session, at)
}

func projectRecordingRows(t *testing.T, f *fixture, projectID string) uint64 {
	t.Helper()
	var n uint64
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT count() FROM recording_chunks WHERE project_id = ?", projectID).Scan(&n); err != nil {
		t.Fatalf("count recording rows: %v", err)
	}
	return n
}

// Without file storage a deletion can't reach the project's recording objects, and
// once their rows went nothing would say that any are left. So it keeps the rows,
// says why it is waiting, and finishes once a pass has the store.
func TestPurgeWithoutFileStorageKeepsRecordingsAndWaits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	f.svc = purge.NewService(f.pg.PgW, f.ch.Conn)
	s3 := testutil.SetupS3(t)
	doomed := f.seedProject(t, "Doomed")
	key := saveChunk(t, f, s3, doomed, requestedAt.AddDate(0, 0, -2))
	f.delete(t, doomed, requestedAt)

	start := requestedAt.Add(time.Hour)
	f.pass(t, start)
	waitForDeletes(t, f.ch)
	refreshProfileKeys(t, f.ch)
	f.pass(t, start.Add(5*time.Minute))
	f.pass(t, start.Add(10*time.Minute))
	if d := f.deletion(t, doomed); d.Status == "done" {
		t.Fatal("status done without file storage; want it to wait on the recordings")
	}
	if n := projectRecordingRows(t, f, doomed); n == 0 {
		t.Fatal("the recording rows went without file storage; nothing now leads to the objects")
	}
	if d := f.deletion(t, doomed); !strings.Contains(d.Error, "file storage") {
		t.Errorf("error %q, want it to name the missing file storage", d.Error)
	}

	f.svc = f.svc.WithRecordings(s3.Store)
	for i := range 4 {
		// Past roundEvery, so the next round queues the recording deletes.
		f.pass(t, start.Add(2*time.Hour+time.Duration(5*i)*time.Minute))
		waitForDeletes(t, f.ch)
	}
	if d := f.deletion(t, doomed); d.Status != "done" {
		t.Fatalf("status %q once the store is back, want done", d.Status)
	}
	if s3.Has(t, key) {
		t.Error("the file is still there")
	}
}
