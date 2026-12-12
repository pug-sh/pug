package recordings

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

type erasureFixture struct {
	pg        *testutil.TestPostgres
	ch        *testutil.TestClickHouse
	store     *s3store.Store
	projectID string
}

func newErasureFixture(t *testing.T) *erasureFixture {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	orgID, projectID := xid.New().String(), xid.New().String()
	if _, err := pg.PgW.Exec(t.Context(), `INSERT INTO orgs (id, display_name) VALUES ($1, 'org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pg.PgW.Exec(t.Context(), `INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, 'project')`, projectID, orgID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return &erasureFixture{pg: pg, ch: testutil.SetupClickHouse(t), store: testutil.SetupS3(t).Store, projectID: projectID}
}

// request stores an erase request for distinctIDs (nil leaves them unfrozen) in
// status, completed at completedAt when that is set.
func (f *erasureFixture) request(t *testing.T, distinctIDs []string, status string, completedAt time.Time) {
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

// chunk is a chunk of a session user-1 recorded, received at received, whose
// object is stored.
func (f *erasureFixture) chunk(t *testing.T, sessionID string, seq int32) (*workerrecordingsv1.ChunkIndexed, string) {
	t.Helper()
	rec := indexedChunk()
	rec.SetProjectId(f.projectID)
	rec.SetSessionId(sessionID)
	rec.SetSequenceNumber(seq)
	key := corerecordings.ChunkKey(rec.GetSessionStartTime().AsTime(), f.projectID, sessionID, rec.GetStreamId(), uint32(seq))
	if err := f.store.Put(t.Context(), key, []byte("chunk")); err != nil {
		t.Fatalf("put chunk: %v", err)
	}
	return rec, key
}

func (f *erasureFixture) process(t *testing.T, p *Processor, rec *workerrecordingsv1.ChunkIndexed) {
	t.Helper()
	data, err := proto.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := p.ProcessMessage(t.Context(), data); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
}

// kept says whether the session's rows and the object at key survived, and fails
// when the two disagree.
func (f *erasureFixture) kept(t *testing.T, sessionID, key string) bool {
	t.Helper()
	rows := map[string]uint64{}
	for _, table := range corerecordings.SessionTables {
		var n uint64
		if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM "+table+" WHERE project_id = ? AND session_id = toUUID(?)",
			f.projectID, sessionID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		rows[table] = n
	}
	_, err := f.store.Get(t.Context(), key)
	object := err == nil
	if err != nil && !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("get object: %v", err)
	}
	for table, n := range rows {
		if (n > 0) != object {
			t.Fatalf("%s has %d rows while the object kept is %v", table, n, object)
		}
	}
	return object
}

// An erasure of the chunk's person that is pending or processing, or completed at
// or after the chunk arrived, covers it: the worker erases the whole session it
// belongs to, the rows already indexed and every object. Anything else leaves the
// chunk indexed.
func TestProcessMessageErasesACoveredChunk(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	received := indexedChunk().GetReceiveTime().AsTime()
	for _, tc := range []struct {
		name    string
		request func(f *erasureFixture, t *testing.T)
		erased  bool
	}{
		{"no request", func(*erasureFixture, *testing.T) {}, false},
		{"pending", func(f *erasureFixture, t *testing.T) { f.request(t, []string{"user-1"}, "pending", time.Time{}) }, true},
		{"processing", func(f *erasureFixture, t *testing.T) { f.request(t, []string{"user-1"}, "processing", time.Time{}) }, true},
		{"completed as the chunk arrived", func(f *erasureFixture, t *testing.T) { f.request(t, []string{"user-1"}, "completed", received) }, true},
		{"completed after it arrived", func(f *erasureFixture, t *testing.T) {
			f.request(t, []string{"user-1"}, "completed", received.Add(time.Hour))
		}, true},
		{"completed just before it arrived", func(f *erasureFixture, t *testing.T) {
			f.request(t, []string{"user-1"}, "completed", received.Add(-time.Millisecond))
		}, false},
		{"failed", func(f *erasureFixture, t *testing.T) { f.request(t, []string{"user-1"}, "failed", time.Time{}) }, false},
		{"pending, identifiers not frozen", func(f *erasureFixture, t *testing.T) { f.request(t, nil, "pending", time.Time{}) }, false},
		{"another person's", func(f *erasureFixture, t *testing.T) { f.request(t, []string{"user-2"}, "processing", time.Time{}) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newErasureFixture(t)
			p := NewProcessor(f.ch.Conn, f.store, dbread.New(f.pg.PgW))
			session := uuid.NewString()
			earlier, earlierKey := f.chunk(t, session, 0)
			f.process(t, p, earlier)
			tc.request(f, t)
			later, laterKey := f.chunk(t, session, 1)
			f.process(t, p, later)
			for _, key := range []string{earlierKey, laterKey} {
				if kept := f.kept(t, session, key); kept == tc.erased {
					t.Fatalf("%s: kept = %v, want %v", key, kept, !tc.erased)
				}
			}
		})
	}
}

// completeOnSend completes an erasure of the chunk's person the moment the
// chunk's row is written, after any check the worker could have made first.
type completeOnSend struct {
	driver.Conn
	complete func()
}

func (c completeOnSend) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	b, err := c.Conn.PrepareBatch(ctx, query, opts...)
	return sendHook{Batch: b, after: c.complete}, err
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

// An erasure that runs whole between the worker's check and its write would find
// no row, and then the row lands. The worker checks after the write instead, so it
// sees that erasure and erases the session itself.
func TestProcessMessageCatchesAnErasureThatRanDuringItsWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newErasureFixture(t)
	conn := completeOnSend{Conn: f.ch.Conn, complete: func() {
		f.request(t, []string{"user-1"}, "completed", time.Now())
	}}
	session := uuid.NewString()
	rec, key := f.chunk(t, session, 0)
	f.process(t, NewProcessor(conn, f.store, dbread.New(f.pg.PgW)), rec)
	if f.kept(t, session, key) {
		t.Fatal("the chunk survived an erasure that completed while it was written")
	}
}
