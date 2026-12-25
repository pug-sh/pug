package erasure

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

// record stores and indexes one chunk of the session distinctID recorded from at, and returns its
// file's key.
func (f *fixture) record(t *testing.T, store recordings.Store, projectID, distinctID, session string, at time.Time) string {
	t.Helper()
	stream := uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: f.orgID, SessionDay: at.UTC().Truncate(24 * time.Hour),
		SessionID: session, StreamID: stream, DistinctID: distinctID,
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	key := recordings.ChunkKey(at, projectID, session, stream, 0)
	if err := store.Put(t.Context(), key, []byte("chunk")); err != nil {
		t.Fatalf("put chunk: %v", err)
	}
	return key
}

// wantRecording checks that the file at key and the session's rows are there, or that none is.
func (f *fixture) wantRecording(t *testing.T, store recordings.Store, projectID, session, key string, want bool) {
	t.Helper()
	_, err := store.Get(t.Context(), key)
	if err != nil && !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("get %s: %v", key, err)
	}
	if got := err == nil; got != want {
		t.Errorf("file %s is there: %t, want %t", key, got, want)
	}
	for _, tb := range recordings.SessionTables {
		var n uint64
		if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM "+tb+" WHERE project_id = ? AND session_id = toUUID(?)",
			projectID, session).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tb, err)
		}
		if got := n > 0; got != want {
			t.Errorf("%s holds %d rows of session %s, want any: %t", tb, n, session, want)
		}
	}
}

// passAfterDeletes runs a pass once every delete queued so far is applied.
func (f *fixture) passAfterDeletes(t *testing.T) {
	t.Helper()
	f.waitForDeletes(t)
	f.pass(t)
}

// The server runs in Asia/Kolkata, where a Date read as a time is still the day before in UTC.
func TestErasureTakesEveryRecordingOfThePerson(t *testing.T) {
	f := newFixtureOn(t, testutil.SetupClickHouseIST)
	store := testutil.SetupS3(t).Store
	f.svc = f.svc.WithRecordings(store)
	pid := f.person(t, 1)
	at := time.Now().Add(-time.Hour)
	other := f.project(t)
	known, anonymous, someoneElses := uuid.NewString(), uuid.NewString(), uuid.NewString()

	gone := map[string]string{
		f.record(t, store, f.projectID, "user-1", known, at):                       known,
		f.record(t, store, f.projectID, "user-1", known, at.Add(-24*time.Hour)):    known, // a second start day
		f.record(t, store, f.projectID, "someone", known, at):                      known, // their session goes whole
		f.record(t, store, f.projectID, "anon-1", anonymous, at.Add(-2*time.Hour)): anonymous,
	}
	kept := f.record(t, store, f.projectID, "someone", someoneElses, at)
	twin := f.record(t, store, other, "user-1", known, at)

	id := f.request(t, text(pid), text("user-1"))
	f.pass(t)             // freezes the request and puts it in a batch
	f.passAfterDeletes(t) // deletes the files, and queues the deletes of the rows
	f.passAfterDeletes(t)

	f.wantCompleted(t, id)
	for key, session := range gone {
		f.wantRecording(t, store, f.projectID, session, key, false)
	}
	f.wantRecording(t, store, f.projectID, someoneElses, kept, true)
	f.wantRecording(t, store, other, known, twin, true)
}

// Without file storage the rows are all that leads to the files, so both stay, and so does the
// request, while everything else of the person goes.
func TestRecordingsWaitForFileStorage(t *testing.T) {
	f := newFixture(t)
	store := testutil.SetupS3(t).Store
	pid := f.person(t, 1)
	session := uuid.NewString()
	key := f.record(t, store, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
	id := f.request(t, text(pid), text("user-1"))

	f.pass(t)
	f.waitForDeletes(t)
	if err := f.svc.Pass(t.Context(), time.Now()); !errors.Is(err, errNoRecordingStore) {
		t.Fatalf("Pass without file storage = %v, want errNoRecordingStore", err)
	}
	f.wantNoRows(t, pid)
	f.wantRecording(t, store, f.projectID, session, key, true)
	if o := f.outcome(t, id); o.status != "processing" {
		t.Errorf("request is %s, want processing", o.status)
	}

	f.svc = f.svc.WithRecordings(store)
	f.pass(t)
	f.passAfterDeletes(t)
	f.wantCompleted(t, id)
	f.wantRecording(t, store, f.projectID, session, key, false)
}

// failOnce fails the first Exec whose query holds match.
type failOnce struct {
	driver.Conn
	match string
}

func (c *failOnce) Exec(ctx context.Context, query string, args ...any) error {
	if c.match != "" && strings.Contains(query, c.match) {
		c.match = ""
		return errInjected
	}
	return c.Conn.Exec(ctx, query, args...)
}

// failingStore fails its first delete.
type failingStore struct {
	recordings.Store
	failed bool
}

func (s *failingStore) DeletePrefix(ctx context.Context, p s3store.Prefix) (int, error) {
	if !s.failed {
		s.failed = true
		return 0, errInjected
	}
	return s.Store.DeletePrefix(ctx, p)
}

var errInjected = errors.New("injected failure")

// Whichever delete fails, the pass says so, and the next one finds the recording again and leaves
// nothing of it.
func TestAFailedRecordingDeleteIsRetried(t *testing.T) {
	for _, step := range []string{"files", "recording_sessions", "recording_chunks"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			store := testutil.SetupS3(t).Store
			if step == "files" {
				f.svc = f.svc.WithRecordings(&failingStore{Store: store})
			} else {
				f.svc = f.svc.WithRecordings(store)
				f.svc.ch = &failOnce{Conn: f.ch.Conn, match: "ALTER TABLE " + step + " DELETE"}
			}
			pid := f.person(t, 1)
			session := uuid.NewString()
			key := f.record(t, store, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
			id := f.request(t, text(pid), text("user-1"))

			f.pass(t)
			f.waitForDeletes(t)
			if err := f.svc.Pass(t.Context(), time.Now()); !errors.Is(err, errInjected) {
				t.Fatalf("Pass = %v, want the injected failure", err)
			}
			if o := f.outcome(t, id); o.status != "processing" {
				t.Fatalf("request is %s after a failed delete, want processing", o.status)
			}
			f.passAfterDeletes(t)
			f.passAfterDeletes(t)
			f.wantCompleted(t, id)
			f.wantRecording(t, store, f.projectID, session, key, false)
		})
	}
}

// While ClickHouse hasn't applied the recording deletes, later passes queue no second copy and
// leave the request open.
func TestRecordingDeletesAreQueuedOnce(t *testing.T) {
	f := newFixture(t)
	store := testutil.SetupS3(t).Store
	f.svc = f.svc.WithRecordings(store)
	pid := f.person(t, 1)
	session := uuid.NewString()
	key := f.record(t, store, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
	id := f.request(t, text(pid), text("user-1"))

	f.pass(t)
	f.stopMerges(t, "recording_sessions")
	f.passAfterDeletes(t)
	f.waitForDeletesOn(t, "recording_chunks")
	f.pass(t)
	for _, tb := range recordings.SessionTables {
		if n := f.commands(t, tb, recordingsMarker); n != 1 {
			t.Errorf("%s holds %d deletes of recordings, want 1", tb, n)
		}
	}
	if o := f.outcome(t, id); o.status != "processing" {
		t.Errorf("request is %s while a delete is unfinished, want processing", o.status)
	}

	f.startMerges(t, "recording_sessions")
	f.passAfterDeletes(t)
	f.wantCompleted(t, id)
	f.wantRecording(t, store, f.projectID, session, key, false)
}

// A migration that adds a table with a distinct_id column adds rows about people.
func TestErasureCoversEveryDistinctIDTable(t *testing.T) {
	f := newFixture(t)
	var got []string
	if err := f.ch.Conn.QueryRow(t.Context(), `
		SELECT groupUniqArray(c.table)
		FROM system.columns AS c
		INNER JOIN system.tables AS tb ON tb.database = c.database AND tb.name = c.table
		WHERE c.database = currentDatabase() AND c.name = 'distinct_id'
		  AND tb.engine NOT IN ('View', 'MaterializedView')`).Scan(&got); err != nil {
		t.Fatalf("list distinct_id tables: %v", err)
	}
	erased := slices.Clone(recordings.SessionTables)
	for _, tb := range tables {
		if tb.key == "distinct_id" {
			erased = append(erased, tb.name)
		}
	}
	slices.Sort(got)
	slices.Sort(erased)
	if !slices.Equal(got, erased) {
		t.Errorf("tables with a distinct_id column are %v, and erasure deletes from %v", got, erased)
	}
}
