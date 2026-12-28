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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

// record saves one chunk of the session distinctID recorded from at, and returns its file's key.
func (f *fixture) record(t *testing.T, s3 *testutil.TestS3, projectID, distinctID, session string, at time.Time) string {
	t.Helper()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: f.orgID, SessionDay: at.UTC().Truncate(24 * time.Hour),
		SessionID: session, StreamID: uuid.NewString(), DistinctID: distinctID,
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	return s3.PutRecording(t, projectID, session, at)
}

// wantRecording checks that the file at key and the session's rows are there, or that none is.
func (f *fixture) wantRecording(t *testing.T, s3 *testutil.TestS3, projectID, session, key string, want bool) {
	t.Helper()
	if got := s3.Has(t, key); got != want {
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

// erasedSessions reads the sessions written down on a request, sorted.
func (f *fixture) erasedSessions(t *testing.T, id string) []string {
	t.Helper()
	var sessions []string
	if err := f.pg.PgW.QueryRow(t.Context(), "select session_ids from compliance_requests where id = $1", id).Scan(&sessions); err != nil {
		t.Fatalf("read the sessions of request %s: %v", id, err)
	}
	slices.Sort(sessions)
	return sessions
}

// passAfterDeletes runs a pass once every delete queued so far is applied.
func (f *fixture) passAfterDeletes(t *testing.T) {
	t.Helper()
	f.waitForDeletes(t)
	f.pass(t)
}

// passUntilQueued runs passes until one queues a recording delete on table.
func (f *fixture) passUntilQueued(t *testing.T, table string) {
	t.Helper()
	for range 4 {
		f.passAfterDeletes(t)
		if f.commands(t, table, recordings.EraseMarker) > 0 {
			return
		}
	}
	t.Fatalf("4 passes queued no recording delete on %s", table)
}

// passUntilCompleted runs passes until one completes the request.
func (f *fixture) passUntilCompleted(t *testing.T, id string) {
	t.Helper()
	for range 4 {
		f.passAfterDeletes(t)
		if f.outcome(t, id).status == "completed" {
			return
		}
	}
	t.Fatalf("request is %s after 4 passes, want completed", f.outcome(t, id).status)
}

// The server runs in Asia/Kolkata, where a Date read as a time is still the day before in UTC.
func TestErasureTakesEveryRecordingOfThePerson(t *testing.T) {
	f := newFixtureOn(t, testutil.SetupClickHouseIST)
	s3 := testutil.SetupS3(t)
	f.svc = f.svc.WithRecordings(s3.Store)
	pid := f.person(t, 1)
	at := time.Now().Add(-time.Hour)
	other := f.project(t)
	known, anonymous, someoneElses := uuid.NewString(), uuid.NewString(), uuid.NewString()

	gone := map[string]string{
		f.record(t, s3, f.projectID, "user-1", known, at):                       known,
		f.record(t, s3, f.projectID, "user-1", known, at.Add(-24*time.Hour)):    known, // a second start day
		f.record(t, s3, f.projectID, "someone", known, at):                      known, // their session goes whole
		f.record(t, s3, f.projectID, "anon-1", anonymous, at.Add(-2*time.Hour)): anonymous,
	}
	kept := f.record(t, s3, f.projectID, "someone", someoneElses, at)
	twin := f.record(t, s3, other, "user-1", known, at)

	id := f.request(t, text(pid), text("user-1"))
	f.pass(t)             // freezes the request and puts it in a batch
	f.passAfterDeletes(t) // deletes the files, and queues the deletes of the summaries
	f.passAfterDeletes(t) // queues the deletes of the chunks' rows
	f.passAfterDeletes(t)

	f.wantCompleted(t, id)
	want := []string{known, anonymous}
	slices.Sort(want)
	if got := f.erasedSessions(t, id); !slices.Equal(got, want) {
		t.Errorf("the request names sessions %v, want %v", got, want)
	}
	for key, session := range gone {
		f.wantRecording(t, s3, f.projectID, session, key, false)
	}
	f.wantRecording(t, s3, f.projectID, someoneElses, kept, true)
	f.wantRecording(t, s3, other, known, twin, true)
}

// Without file storage the rows are all that leads to the files, so both stay, and so does the
// request, while everything else of the person goes.
func TestRecordingsWaitForFileStorage(t *testing.T) {
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	pid := f.person(t, 1)
	session := uuid.NewString()
	key := f.record(t, s3, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
	id := f.request(t, text(pid), text("user-1"))

	f.pass(t)
	f.waitForDeletes(t)
	if err := f.svc.Pass(t.Context(), time.Now()); !errors.Is(err, errNoRecordingStore) {
		t.Fatalf("Pass without file storage = %v, want errNoRecordingStore", err)
	}
	f.wantNoRows(t, pid)
	f.wantRecording(t, s3, f.projectID, session, key, true)
	if o := f.outcome(t, id); o.status != "processing" {
		t.Errorf("request is %s, want processing", o.status)
	}

	f.svc = f.svc.WithRecordings(s3.Store)
	f.passUntilCompleted(t, id)
	f.wantRecording(t, s3, f.projectID, session, key, false)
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
			s3 := testutil.SetupS3(t)
			if step == "files" {
				f.svc = f.svc.WithRecordings(&failingStore{Store: s3.Store})
			} else {
				f.svc = f.svc.WithRecordings(s3.Store)
				f.svc.ch = &failOnce{Conn: f.ch.Conn, match: "ALTER TABLE " + step + " DELETE"}
			}
			pid := f.person(t, 1)
			session := uuid.NewString()
			key := f.record(t, s3, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
			id := f.request(t, text(pid), text("user-1"))

			f.pass(t)
			if step == "recording_chunks" {
				f.passUntilQueued(t, "recording_sessions") // these rows go a pass before
			}
			f.waitForDeletes(t)
			if err := f.svc.Pass(t.Context(), time.Now()); !errors.Is(err, errInjected) {
				t.Fatalf("Pass = %v, want the injected failure", err)
			}
			if o := f.outcome(t, id); o.status != "processing" {
				t.Fatalf("request is %s after a failed delete, want processing", o.status)
			}
			if got := f.erasedSessions(t, id); !slices.Equal(got, []string{session}) {
				t.Errorf("the request names sessions %v once their delete began, want %s", got, session)
			}
			f.passUntilCompleted(t, id)
			f.wantRecording(t, s3, f.projectID, session, key, false)
		})
	}
}

// While ClickHouse hasn't applied a recording delete, later passes queue no second copy of it and
// leave the request open, though this connection's reads already leave out the rows it deletes.
func TestRecordingDeletesAreQueuedOnce(t *testing.T) {
	for _, stuck := range recordings.SessionTables {
		t.Run(stuck, func(t *testing.T) {
			f := newFixture(t)
			s3 := testutil.SetupS3(t)
			f.svc = NewService(f.pg.PgW, f.connWith(t, "apply_mutations_on_fly", "1"), f.answers).WithRecordings(s3.Store)
			pid := f.person(t, 1)
			session := uuid.NewString()
			key := f.record(t, s3, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
			id := f.request(t, text(pid), text("user-1"))

			f.stopMerges(t, stuck)
			f.passUntilQueued(t, stuck)
			f.waitForDeletesOn(t, slices.DeleteFunc(slices.Concat(allTables, recordings.SessionTables),
				func(tb string) bool { return tb == stuck })...)
			f.pass(t)
			if n := f.commands(t, stuck, recordings.EraseMarker); n != 1 {
				t.Errorf("%s holds %d deletes of recordings, want 1", stuck, n)
			}
			if o := f.outcome(t, id); o.status != "processing" {
				t.Errorf("request is %s while a delete is unfinished, want processing", o.status)
			}

			f.startMerges(t, stuck)
			f.passUntilCompleted(t, id)
			f.wantRecording(t, s3, f.projectID, session, key, false)
		})
	}
}

// A killed delete leaves its rows, and the next pass queues it again. The session's summary names
// someone else here, so only the rows of its chunks can lead that pass back to it.
func TestAKilledRecordingDeleteIsQueuedAgain(t *testing.T) {
	for _, killed := range recordings.SessionTables {
		t.Run(killed, func(t *testing.T) {
			f := newFixture(t)
			s3 := testutil.SetupS3(t)
			f.svc = f.svc.WithRecordings(s3.Store)
			pid := f.person(t, 1)
			session, at := uuid.NewString(), time.Now().Add(-time.Hour)
			theirs := f.record(t, s3, f.projectID, "someone", session, at)
			key := f.record(t, s3, f.projectID, "user-1", session, at)
			var names string
			if err := f.ch.Conn.Exec(t.Context(), "OPTIMIZE TABLE recording_sessions FINAL"); err != nil {
				t.Fatalf("merge the session's summary: %v", err)
			}
			if err := f.ch.Conn.QueryRow(t.Context(), "SELECT distinct_id FROM recording_sessions").Scan(&names); err != nil || names != "someone" {
				t.Fatalf("the summary names %q (%v), want someone", names, err)
			}
			id := f.request(t, text(pid), text("user-1"))

			f.stopMerges(t, killed)
			f.passUntilQueued(t, killed)
			f.killNamed(t, killed, recordings.EraseMarker)
			f.startMerges(t, killed)

			f.passUntilCompleted(t, id)
			f.wantRecording(t, s3, f.projectID, session, key, false)
			f.wantRecording(t, s3, f.projectID, session, theirs, false)
		})
	}
}

// `pug cron recordings` deletes a session's rows from both tables at once, so its summary can be
// all that is left. While that names the person, the request waits, and a pass erases it.
func TestASummaryLeftAloneIsErased(t *testing.T) {
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	f.svc = f.svc.WithRecordings(s3.Store)
	pid := f.person(t, 1)
	session, at := uuid.NewString(), time.Now().Add(-time.Hour)
	key := f.record(t, s3, f.projectID, "user-1", session, at)
	f.stopMerges(t, "recording_sessions")
	if _, err := recordings.EraseSessions(t.Context(), f.ch.Conn, s3.Store,
		[]recordings.Session{{ProjectID: f.projectID, ID: session, Day: at}}); err != nil {
		t.Fatalf("EraseSessions: %v", err)
	}
	id := f.request(t, text(pid), text("user-1"))

	f.pass(t)
	f.waitForDeletesOn(t, append(slices.Clone(allTables), "recording_chunks")...)
	f.pass(t)
	if o := f.outcome(t, id); o.status != "processing" {
		t.Errorf("request is %s while the summary is left, want processing", o.status)
	}

	f.killNamed(t, "recording_sessions", recordings.EraseMarker)
	f.startMerges(t, "recording_sessions")
	f.passUntilCompleted(t, id)
	f.wantRecording(t, s3, f.projectID, session, key, false)
}

// A recording delete that keeps failing holds up only people with recordings, and each pass says
// why it fails.
func TestAFailingRecordingDeleteHoldsOnlyPeopleWithRecordings(t *testing.T) {
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	f.svc = f.svc.WithRecordings(s3.Store)
	pid := f.person(t, 1)
	session := uuid.NewString()
	key := f.record(t, s3, f.projectID, "user-1", session, time.Now().Add(-time.Hour))
	// Accepted, then fails on every part: platform is not a number.
	if err := f.ch.Conn.Exec(t.Context(), "ALTER TABLE recording_sessions DELETE WHERE toUInt32(platform) = 1 AND "+
		recordings.EraseMarker+" SETTINGS mutations_sync = 0"); err != nil {
		t.Fatalf("queue a failing delete: %v", err)
	}
	f.waitForAFailingDelete(t)
	recorded := f.request(t, text(pid), text("user-1"))
	other := f.request(t, pgtype.Text{}, text("user-2"))

	f.pass(t)
	f.waitForDeletesOn(t, allTables...)
	if err := f.svc.Pass(t.Context(), time.Now()); err == nil || !strings.Contains(err.Error(), "recording_sessions is failing") {
		t.Errorf("Pass = %v, want an error naming the failing delete", err)
	}
	f.wantCompleted(t, other)
	if o := f.outcome(t, recorded); o.status != "processing" {
		t.Errorf("request is %s with a recording left, want processing", o.status)
	}

	f.killNamed(t, "recording_sessions", recordings.EraseMarker)
	f.passUntilCompleted(t, recorded)
	f.wantRecording(t, s3, f.projectID, session, key, false)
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
