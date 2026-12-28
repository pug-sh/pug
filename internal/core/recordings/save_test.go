package recordings_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/recordings"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/s3store"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

type saveFixture struct {
	pg        *testutil.TestPostgres
	ch        *testutil.TestClickHouse
	store     *s3store.Store
	js        jetstream.JetStream
	projectID string
}

func newSaveFixture(t *testing.T, ch *testutil.TestClickHouse) *saveFixture {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	orgID, projectID := xid.New().String(), xid.New().String()
	if _, err := pg.PgW.Exec(t.Context(), `INSERT INTO orgs (id, display_name) VALUES ($1, 'org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pg.PgW.Exec(t.Context(), `INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, 'project')`, projectID, orgID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	js := testutil.SetupNATS(t).JetStream(t)
	return &saveFixture{pg: pg, ch: ch, store: testutil.SetupS3(t).Store, js: js, projectID: projectID}
}

var wholeBatch = recordings.SaveConfig{BatchMaxBytes: 1 << 30, BatchMaxChunks: 1000}

func (f *saveFixture) save(t *testing.T, cfg recordings.SaveConfig) {
	t.Helper()
	if err := recordings.NewSaver(f.js, f.ch.Conn, f.store, dbread.New(f.pg.PgW), dbwrite.New(f.pg.PgW), cfg).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// chunk is one uploaded chunk of session, recorded by user-1, whose bytes say which one it is.
func (f *saveFixture) chunk(session, stream string, seq int32) *workerrecordingsv1.UploadedChunk {
	// The session's day is Dec 7, though it is Dec 8 in India already, and the tab opened on Dec 8.
	start := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	return workerrecordingsv1.UploadedChunk_builder{
		ProjectId:        proto.String(f.projectID),
		OrgId:            proto.String("org1"),
		SessionId:        proto.String(session),
		StreamId:         proto.String(stream),
		SequenceNumber:   proto.Int32(seq),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(start),
		StreamStartTime:  timestamppb.New(start.Add(2 * time.Hour)),
		FirstEventTime:   timestamppb.New(start.Add(time.Second)),
		LastEventTime:    timestamppb.New(start.Add(10 * time.Second)),
		PageUrl:          proto.String("https://shop.example/"),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_RAGE_CLICK.Enum(),
		RageClickCount:   proto.Int32(4),
		DeadClickCount:   proto.Int32(2),
		Data:             fmt.Appendf(nil, "%s/%d ", stream[:8], seq),
		Counted:          proto.Bool(true),
		Bot:              proto.Bool(true),
		ReceiveTime:      timestamppb.New(start.Add(time.Minute)),
	}.Build()
}

func (f *saveFixture) upload(t *testing.T, chunks ...*workerrecordingsv1.UploadedChunk) {
	t.Helper()
	pub := recordings.NewChunkPublisher(f.js)
	for _, c := range chunks {
		if err := pub.Publish(t.Context(), c); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
}

func (f *saveFixture) waiting(t *testing.T) uint64 {
	t.Helper()
	return streamMsgs(t, f.js, natsdeps.RecordingsStream)
}

// play reads a stream's chunks as playback does, one string a chunk.
func (f *saveFixture) play(t *testing.T, session, stream string) []string {
	t.Helper()
	metas, err := recordings.ReadChunkMeta(t.Context(), f.ch.Conn, f.projectID, session, stream, 0, 1000)
	if err != nil {
		t.Fatalf("ReadChunkMeta: %v", err)
	}
	data, err := recordings.ReadChunks(t.Context(), f.store, metas)
	if err != nil {
		t.Fatalf("ReadChunks: %v", err)
	}
	out := make([]string, len(data))
	for i, d := range data {
		out[i] = string(d)
	}
	return out
}

func played(stream string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s/%d ", stream[:8], i)
	}
	return out
}

// objects are the files a session's rows name, those of a repeated run's first try included.
func (f *saveFixture) objects(t *testing.T, session string) []string {
	t.Helper()
	rows, err := f.ch.Conn.Query(t.Context(), `SELECT DISTINCT object FROM recording_chunks WHERE session_id = toUUID(?) ORDER BY object`, session)
	if err != nil {
		t.Fatalf("read objects: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			t.Fatalf("scan object: %v", err)
		}
		out = append(out, o)
	}
	return out
}

// Two tabs take turns, so their chunks alternate in the session's one file, and each plays its own.
func TestSaveStoresASessionAsOneFile(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouseIST(t))
	session, tab1, tab2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	other, otherTab := uuid.NewString(), uuid.NewString()
	for seq := range int32(3) {
		f.upload(t, f.chunk(session, tab1, seq), f.chunk(other, otherTab, seq), f.chunk(session, tab2, seq))
	}

	f.save(t, wholeBatch)

	for _, tab := range []string{tab1, tab2} {
		if got, want := f.play(t, session, tab), played(tab, 3); !slices.Equal(got, want) {
			t.Errorf("tab plays %q, want %q", got, want)
		}
	}
	if got, want := f.play(t, other, otherTab), played(otherTab, 3); !slices.Equal(got, want) {
		t.Errorf("the other session plays %q, want %q", got, want)
	}
	// The other session's first chunk was the second to arrive.
	objects, name := f.objects(t, other), "recordings/2026-12-07/"+f.projectID+"/"+other+"/2-"
	if len(objects) != 1 || !strings.HasPrefix(objects[0], name) {
		t.Errorf("the other session is in %q, want one file, %s<time>.gz", objects, name)
	}
	if n := f.waiting(t); n != 0 {
		t.Errorf("%d chunks still waiting", n)
	}

	var row string
	if err := f.ch.Conn.QueryRow(t.Context(), `
		SELECT concatWithSeparator(' ', org_id, session_day, toUnixTimestamp64Milli(first_event_at), toUnixTimestamp64Milli(last_event_at),
			page_url, platform, trigger, rage_clicks, dead_clicks, bytes, counted, bot)
		FROM recording_chunks FINAL WHERE stream_id = toUUID(?) AND seq = 0`, tab1).Scan(&row); err != nil {
		t.Fatalf("read the row: %v", err)
	}
	c := f.chunk(session, tab1, 0)
	if want := fmt.Sprintf("org1 2026-12-07 %d %d https://shop.example/ web rage_click 4 2 %d 1 1",
		c.GetFirstEventTime().AsTime().UnixMilli(), c.GetLastEventTime().AsTime().UnixMilli(), len(c.GetData())); row != want {
		t.Errorf("row = %s, want %s", row, want)
	}
}

func TestASessionSplitOverBatchesPlaysInOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	for name, cfg := range map[string]recordings.SaveConfig{
		"3 chunks a batch": {BatchMaxBytes: 1 << 30, BatchMaxChunks: 3},
		"3 chunks' bytes":  {BatchMaxBytes: 33, BatchMaxChunks: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSaveFixture(t, testutil.SetupClickHouse(t))
			session, tab1, tab2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
			// tab1's second chunk starts as far into the second file as its first ends in the first.
			f.upload(t, f.chunk(session, tab2, 0), f.chunk(session, tab1, 0), f.chunk(session, tab2, 1),
				f.chunk(session, tab2, 2), f.chunk(session, tab2, 3), f.chunk(session, tab1, 1))

			f.save(t, cfg)

			for tab, n := range map[string]int{tab1: 2, tab2: 4} {
				if got, want := f.play(t, session, tab), played(tab, n); !slices.Equal(got, want) {
					t.Errorf("tab plays %q, want %q", got, want)
				}
			}
			if objects := f.objects(t, session); len(objects) != 2 {
				t.Errorf("the session is in %q, want a file for each of 2 batches", objects)
			}
		})
	}
}

// A batch that read nothing would purge up to nothing, which NATS takes as everything.
func TestALimitOfZeroLosesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session, tab := uuid.NewString(), uuid.NewString()
	f.upload(t, f.chunk(session, tab, 0), f.chunk(session, tab, 1))

	f.save(t, recordings.SaveConfig{})

	if got, want := f.play(t, session, tab), played(tab, 2); !slices.Equal(got, want) {
		t.Errorf("plays %q, want %q", got, want)
	}
}

type brokenStore struct{ recordings.Store }

func (brokenStore) Put(context.Context, string, io.ReadSeeker) error {
	return errors.New("storage is down")
}

type noDeletes struct{ recordings.Store }

func (noDeletes) DeletePrefix(context.Context, s3store.Prefix) (int, error) {
	return 0, errors.New("storage is down")
}

type brokenReads struct{ dbread.DBTX }

func (brokenReads) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("Postgres is down")
}

type brokenInserts struct{ driver.Conn }

func (brokenInserts) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return nil, errors.New("ClickHouse is down")
}

// A run that fails at any step leaves its chunks waiting, and the next one saves each once, under
// the file name the failed run used.
func TestAFailedRunIsRepeated(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session, tab := uuid.NewString(), uuid.NewString()
	f.upload(t, f.chunk(session, tab, 0), f.chunk(session, tab, 1))
	erasures, ledger := dbread.New(f.pg.PgW), dbwrite.New(f.pg.PgW)

	for _, tc := range []struct {
		name  string
		saver *recordings.Saver
	}{
		{"storing files", recordings.NewSaver(f.js, f.ch.Conn, brokenStore{f.store}, erasures, ledger, wholeBatch)},
		{"inserting rows", recordings.NewSaver(f.js, brokenInserts{f.ch.Conn}, f.store, erasures, ledger, wholeBatch)},
		{"checking erasures", recordings.NewSaver(f.js, f.ch.Conn, f.store, dbread.New(brokenReads{f.pg.PgW}), ledger, wholeBatch)},
	} {
		if err := tc.saver.Run(t.Context()); err == nil {
			t.Fatalf("%s failed, and the run did not", tc.name)
		}
		if n := f.waiting(t); n != 2 {
			t.Fatalf("%s failed: %d chunks waiting, want both", tc.name, n)
		}
	}

	f.upload(t, f.chunk(session, tab, 2))
	f.save(t, wholeBatch)
	if got, want := f.play(t, session, tab), played(tab, 3); !slices.Equal(got, want) {
		t.Errorf("plays %q, want %q", got, want)
	}
	if objects := f.objects(t, session); len(objects) != 1 {
		t.Errorf("the session is in %q, want one file", objects)
	}
}

func TestUploadsDuringARunAreKept(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	const sessions, chunks = 4, 50
	ids := make([]string, sessions)
	var wg sync.WaitGroup
	for i := range ids {
		ids[i] = uuid.NewString()
		wg.Go(func() {
			pub := recordings.NewChunkPublisher(f.js)
			for seq := range int32(chunks) {
				if err := pub.Publish(t.Context(), f.chunk(ids[i], ids[i], seq)); err != nil {
					t.Errorf("publish: %v", err)
				}
			}
		})
	}
	uploaded := make(chan struct{})
	go func() { wg.Wait(); close(uploaded) }()
	for done := false; !done; {
		select {
		case <-uploaded:
			done = true
		default:
		}
		f.save(t, recordings.SaveConfig{BatchMaxBytes: 1 << 30, BatchMaxChunks: 7})
	}
	for _, id := range ids {
		if got, want := f.play(t, id, id), played(id, chunks); !slices.Equal(got, want) {
			t.Errorf("plays %d chunks %q, want %d", len(got), got, chunks)
		}
	}
	if n := f.waiting(t); n != 0 {
		t.Errorf("%d chunks still waiting", n)
	}
}

func TestSaveDropsAChunkItCannotSave(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session, tab := uuid.NewString(), uuid.NewString()
	bad := map[string]func(*workerrecordingsv1.UploadedChunk){
		"no project":          func(c *workerrecordingsv1.UploadedChunk) { c.ClearProjectId() },
		"a project in a path": func(c *workerrecordingsv1.UploadedChunk) { c.SetProjectId("../x") },
		"no org":              func(c *workerrecordingsv1.UploadedChunk) { c.ClearOrgId() },
		"no person":           func(c *workerrecordingsv1.UploadedChunk) { c.ClearDistinctId() },
		"session not a UUID":  func(c *workerrecordingsv1.UploadedChunk) { c.SetSessionId("s1") },
		"stream not a UUID":   func(c *workerrecordingsv1.UploadedChunk) { c.SetStreamId("t1") },
		"a time missing":      func(c *workerrecordingsv1.UploadedChunk) { c.ClearLastEventTime() },
		"negative seq":        func(c *workerrecordingsv1.UploadedChunk) { c.SetSequenceNumber(-1) },
		"no bytes":            func(c *workerrecordingsv1.UploadedChunk) { c.ClearData() },
	}
	f.upload(t, f.chunk(session, tab, 0))
	if _, err := f.js.Publish(t.Context(), natsdeps.RecordingsChunksSubject+".0", []byte("not a chunk")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	for _, spoil := range bad {
		c := f.chunk(uuid.NewString(), tab, 7)
		spoil(c)
		f.upload(t, c)
	}
	f.upload(t, f.chunk(session, tab, 1))

	f.save(t, wholeBatch)

	if got, want := f.play(t, session, tab), played(tab, 2); !slices.Equal(got, want) {
		t.Errorf("plays %q, want %q", got, want)
	}
	var rows uint64
	if err := f.ch.Conn.QueryRow(t.Context(), `SELECT count() FROM recording_chunks`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 2 {
		t.Errorf("%d rows, want only the 2 good chunks'", rows)
	}
	if n := f.waiting(t); n != 0 {
		t.Errorf("%d chunks still waiting", n)
	}
}

// erasure stores an erase request naming distinctIDs (nil leaves them unfrozen) in status,
// completed at completedAt when that is set.
func (f *saveFixture) erasure(t *testing.T, distinctIDs []string, status string, completedAt time.Time) {
	t.Helper()
	var completed *time.Time
	if !completedAt.IsZero() {
		completed = &completedAt
	}
	if _, err := f.pg.PgW.Exec(t.Context(), `
		INSERT INTO compliance_requests (id, project_id, kind, external_id, status, distinct_ids, completed_at)
		VALUES ($1, $2, 'erase', 'subject', $3, $4, $5)`,
		xid.New().String(), f.projectID, status, distinctIDs, completed); err != nil {
		t.Fatalf("insert request: %v", err)
	}
}

// kept says whether the session's rows and files survived, and fails when the two disagree. It
// deletes the files to count them.
func (f *saveFixture) kept(t *testing.T, session string) bool {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for unfinished := uint64(1); unfinished > 0; time.Sleep(50 * time.Millisecond) {
		if err := f.ch.Conn.QueryRow(t.Context(),
			`SELECT count() FROM system.mutations WHERE database = currentDatabase() AND NOT is_done`).Scan(&unfinished); err != nil {
			t.Fatalf("read the mutations: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the deletes never finished")
		}
	}
	folder, err := s3store.SessionPrefix(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), f.projectID, session)
	if err != nil {
		t.Fatalf("name the session's folder: %v", err)
	}
	files, err := f.store.DeletePrefix(t.Context(), folder)
	if err != nil {
		t.Fatalf("count the files: %v", err)
	}
	for _, table := range recordings.SessionTables {
		var rows uint64
		if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM "+table+" WHERE project_id = ? AND session_id = toUUID(?)",
			f.projectID, session).Scan(&rows); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if (rows > 0) != (files > 0) {
			t.Fatalf("%s has %d rows, and storage %d files", table, rows, files)
		}
	}
	return files > 0
}

// An erasure of the chunk's person that is still open, or that completed at or after the chunk
// arrived, covers it: the job erases its whole session, what an earlier run saved included. It
// leaves another project's person with the same id alone, though one batch carries both.
func TestSaveErasesACoveredSession(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	arrived := (&saveFixture{}).chunk(uuid.NewString(), uuid.NewString(), 0).GetReceiveTime().AsTime()
	user := []string{"user-1"}
	for _, tc := range []struct {
		name        string
		distinctIDs []string
		status      string
		completedAt time.Time
		erased      bool
	}{
		{"pending", user, "pending", time.Time{}, true},
		{"processing", user, "processing", time.Time{}, true},
		{"completed as the chunk arrived", user, "completed", arrived, true},
		{"completed after it arrived", user, "completed", arrived.Add(time.Hour), true},
		{"completed just before it arrived", user, "completed", arrived.Add(-time.Millisecond), false},
		{"failed", user, "failed", time.Time{}, false},
		{"pending, identifiers not frozen", nil, "pending", time.Time{}, false},
		{"another person's", []string{"user-2"}, "processing", time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveFixture(t, testutil.SetupClickHouse(t))
			session, tab, theirs := uuid.NewString(), uuid.NewString(), uuid.NewString()
			f.upload(t, f.chunk(session, tab, 0))
			f.save(t, wholeBatch)
			f.erasure(t, tc.distinctIDs, tc.status, tc.completedAt)
			them := *f
			them.projectID = "another-project"
			later, earlier := them.chunk(theirs, tab, 0), them.chunk(theirs, tab, 1)
			later.SetReceiveTime(timestamppb.New(arrived.Add(2 * time.Hour)))
			earlier.SetReceiveTime(timestamppb.New(arrived.Add(-time.Hour)))
			f.upload(t, later, f.chunk(session, tab, 1), earlier)
			f.save(t, wholeBatch)
			if kept := f.kept(t, session); kept == tc.erased {
				t.Errorf("the session is kept = %v, want %v", kept, !tc.erased)
			}
			if !them.kept(t, theirs) {
				t.Error("the other project's session was erased")
			}
		})
	}
}

// An erasure takes a session whole, so the chunks that follow go too, whoever they name.
func TestAnErasedSessionStaysErasedInTheNextBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session, tab := uuid.NewString(), uuid.NewString()
	f.erasure(t, []string{"user-1"}, "processing", time.Time{})
	rest := f.chunk(session, tab, 1)
	rest.SetDistinctId("user-2")
	f.upload(t, f.chunk(session, tab, 0), rest)

	f.save(t, recordings.SaveConfig{BatchMaxBytes: 1 << 30, BatchMaxChunks: 1})

	if f.kept(t, session) {
		t.Error("the next batch brought back a session the erasure took")
	}
}

// The erasure pass took this one, and wrote its id as ClickHouse gives it, in lower case.
func TestAnErasedSessionStaysErasedInALaterRun(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	arrived := (&saveFixture{}).chunk(uuid.NewString(), uuid.NewString(), 0).GetReceiveTime().AsTime()
	for _, tc := range []struct {
		name        string
		completedAt time.Time
		erased      bool
	}{
		{"completed as the chunk arrived", arrived, true},
		{"completed just before it arrived", arrived.Add(-time.Millisecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveFixture(t, testutil.SetupClickHouse(t))
			session := uuid.NewString()
			f.erasure(t, []string{"user-1"}, "completed", tc.completedAt)
			if _, err := f.pg.PgW.Exec(t.Context(), `UPDATE compliance_requests SET session_ids = $1`, []string{session}); err != nil {
				t.Fatalf("record the erased session: %v", err)
			}
			rest := f.chunk(strings.ToUpper(session), uuid.NewString(), 1)
			rest.SetDistinctId("user-2")
			older := f.chunk(uuid.NewString(), uuid.NewString(), 0) // the job reads the erasures since this one
			older.SetDistinctId("user-2")
			older.SetReceiveTime(timestamppb.New(arrived.Add(-time.Hour)))
			f.upload(t, older, rest)

			f.save(t, wholeBatch)

			if kept := f.kept(t, session); kept == tc.erased {
				t.Errorf("the session is kept = %v, want %v", kept, !tc.erased)
			}
		})
	}
}

// eraseOnSend completes an erasure of the chunk's person the moment its row is written, after any
// check the job could have made first.
type eraseOnSend struct {
	driver.Conn
	erase func()
}

func (c eraseOnSend) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	b, err := c.Conn.PrepareBatch(ctx, query, opts...)
	return sendHook{Batch: b, after: c.erase}, err
}

type sendHook struct {
	driver.Batch
	after func()
}

func (b sendHook) Send() error {
	err := b.Batch.Send()
	b.after()
	return err
}

// An erasure that ran whole before the rows were written found none, and so checking before the
// insert would miss it.
func TestSaveCatchesAnErasureThatRanDuringItsInsert(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session := uuid.NewString()
	f.upload(t, f.chunk(session, uuid.NewString(), 0))
	conn := eraseOnSend{Conn: f.ch.Conn, erase: func() { f.erasure(t, []string{"user-1"}, "completed", time.Now()) }}
	if err := recordings.NewSaver(f.js, conn, f.store, dbread.New(f.pg.PgW), dbwrite.New(f.pg.PgW), wholeBatch).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.kept(t, session) {
		t.Fatal("the session survived an erasure that completed while it was saved")
	}
}

// Files the job can't erase keep the batch waiting, so the next run tries again.
func TestAFailedEraseKeepsTheBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newSaveFixture(t, testutil.SetupClickHouse(t))
	session := uuid.NewString()
	f.upload(t, f.chunk(session, uuid.NewString(), 0))
	f.erasure(t, []string{"user-1"}, "processing", time.Time{})
	if err := recordings.NewSaver(f.js, f.ch.Conn, noDeletes{f.store}, dbread.New(f.pg.PgW), dbwrite.New(f.pg.PgW), wholeBatch).Run(t.Context()); err == nil {
		t.Fatal("the erase failed, and the run did not")
	}
	if n := f.waiting(t); n != 1 {
		t.Fatalf("%d chunks waiting, want 1", n)
	}
	f.save(t, wholeBatch)
	if f.kept(t, session) {
		t.Fatal("the session survived the next run")
	}
}
