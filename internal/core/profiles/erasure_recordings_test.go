package profiles_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/core/recordings"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// seedRecordedSession stores and indexes one chunk of a session distinctID
// recorded, and returns the session id and the chunk's key.
func seedRecordedSession(t *testing.T, ch *testutil.TestClickHouse, store recordings.Store, projectID, distinctID string, at time.Time) (string, string) {
	t.Helper()
	session, stream := uuid.NewString(), uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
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
	return session, key
}

func recordingRows(t *testing.T, ch *testutil.TestClickHouse, table, projectID, sessionID string) uint64 {
	t.Helper()
	return chCount(t, context.Background(), ch,
		"SELECT count() FROM "+table+" WHERE project_id = ? AND session_id = toUUID(?)", projectID, sessionID)
}

func newNATS(t *testing.T) *natsdeps.NATSClient {
	t.Helper()
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)
	nc, err := natsdeps.New(t.Context())
	if err != nil {
		t.Fatalf("create nats client: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// Every session the subject recorded under any of their ids goes, objects and
// rows; another person's stays.
func TestErasureDeletesRecordingObjectsAndRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	store := testutil.SetupS3(t).Store
	natsClient := newNATS(t)
	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const externalID, anonID, otherID = "rec-erase@example.com", "anon-rec-1", "someone-else"
	profileID := xid.New().String()
	if _, err := dbwrite.New(pg.PgW).UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
		ID: profileID, ProjectID: projectID, ExternalID: postgres.NewText(externalID), Properties: map[string]any{},
	}); err != nil {
		t.Fatalf("seed pg profile: %v", err)
	}
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		anonID, profileID, externalID, projectID); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	for _, id := range []string{externalID, anonID, otherID} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, id, "page_view", uuid.NewString(),
			map[string]string{}, map[string]string{}, now)
	}
	identified, identifiedKey := seedRecordedSession(t, ch, store, projectID, externalID, now.Add(-time.Hour))
	anonymous, anonymousKey := seedRecordedSession(t, ch, store, projectID, anonID, now.Add(-2*time.Hour))
	other, otherKey := seedRecordedSession(t, ch, store, projectID, otherID, now.Add(-time.Hour))

	svc := profiles.NewService(pg.PgW, ch.Conn, natsClient).WithRecordings(store)
	requestID, _, err := svc.RequestErasureByID(ctx, projectID, profileID, "")
	if err != nil {
		t.Fatalf("RequestErasureByID: %v", err)
	}
	if err := svc.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("ExecuteErasure: %v", err)
	}

	for _, key := range []string{identifiedKey, anonymousKey} {
		if _, err := store.Get(ctx, key); !errors.Is(err, s3store.ErrNotFound) {
			t.Errorf("%s: Get err = %v, want ErrNotFound", key, err)
		}
	}
	if _, err := store.Get(ctx, otherKey); err != nil {
		t.Errorf("another person's chunk: %v, want kept", err)
	}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		for _, session := range []string{identified, anonymous} {
			if n := recordingRows(t, ch, table, projectID, session); n != 0 {
				t.Errorf("%s keeps %d rows of an erased session", table, n)
			}
		}
		if n := recordingRows(t, ch, table, projectID, other); n == 0 {
			t.Errorf("%s lost another person's session", table)
		}
	}
}

// failOnce fails the first Exec whose query contains match.
type failOnce struct {
	driver.Conn
	match  string
	failed atomic.Bool
}

func (c *failOnce) Exec(ctx context.Context, query string, args ...any) error {
	if strings.Contains(query, c.match) && c.failed.CompareAndSwap(false, true) {
		return errors.New("injected failure")
	}
	return c.Conn.Exec(ctx, query, args...)
}

// Objects go before rows, so a retry after a failed row delete still finds the
// sessions through their rows, and completes.
func TestErasureRetryAfterObjectDeletionStillCompletes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	store := testutil.SetupS3(t).Store
	natsClient := newNATS(t)
	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const ghostID = "rec-ghost@example.com"
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, ghostID, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, now)
	session, key := seedRecordedSession(t, ch, store, projectID, ghostID, now.Add(-time.Hour))

	conn := &failOnce{Conn: ch.Conn, match: "ALTER TABLE recording_chunks DELETE"}
	svc := profiles.NewService(pg.PgW, conn, natsClient).WithRecordings(store)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectID, ghostID, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := svc.ExecuteErasure(ctx, projectID, requestID); err == nil {
		t.Fatal("first ExecuteErasure succeeded; want the injected row-delete failure")
	}
	if _, err := store.Get(ctx, key); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("after the failed run: Get err = %v, want the object already gone", err)
	}

	if err := svc.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("retried ExecuteErasure: %v", err)
	}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		if n := recordingRows(t, ch, table, projectID, session); n != 0 {
			t.Errorf("%s keeps %d rows after the retry", table, n)
		}
	}
	dr, err := svc.GetDeletionRequest(ctx, projectID, requestID)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) != profiles.ComplianceStatusCompleted {
		t.Errorf("status = %q, want completed", dr.Status)
	}
}

// Without file storage an erasure can't delete the subject's recording objects,
// and once their rows went nothing would lead to them. So it fails, keeping the
// rows, and the retry with a store completes.
func TestErasureWithoutFileStorageRefusesToComplete(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	store := testutil.SetupS3(t).Store
	natsClient := newNATS(t)
	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const subject = "rec-nostore@example.com"
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, subject, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, now)
	session, key := seedRecordedSession(t, ch, store, projectID, subject, now.Add(-time.Hour))

	bare := profiles.NewService(pg.PgW, ch.Conn, natsClient)
	requestID, _, err := bare.RequestErasureByExternalID(ctx, projectID, subject, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := bare.ExecuteErasure(ctx, projectID, requestID); err == nil {
		t.Fatal("ExecuteErasure completed without file storage; want an error")
	}
	if n := recordingRows(t, ch, "recording_chunks", projectID, session); n == 0 {
		t.Fatal("the recording rows went without file storage; nothing now leads to the objects")
	}
	dr, err := bare.GetDeletionRequest(ctx, projectID, requestID)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) == profiles.ComplianceStatusCompleted {
		t.Fatal("status completed without file storage")
	}

	if err := bare.WithRecordings(store).ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("retried ExecuteErasure with a store: %v", err)
	}
	if _, err := store.Get(ctx, key); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("Get err = %v, want ErrNotFound", err)
	}
}

// Another project holding the same distinct id and the very same session and stream
// ids keeps its recording: an erasure is scoped to its project.
func TestErasureLeavesAnotherProjectsSameIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	store := testutil.SetupS3(t).Store
	natsClient := newNATS(t)
	projectID, otherProject := seedProject(t, ctx, pg), seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const subject = "rec-twin@example.com"
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, subject, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, now)
	at := now.Add(-time.Hour)
	session, key := seedRecordedSession(t, ch, store, projectID, subject, at)

	// The twin: the other project's copy of the same session, stream and person.
	var stream string
	if err := ch.Conn.QueryRow(ctx, `SELECT toString(stream_id) FROM recording_chunks WHERE project_id = ? AND session_id = toUUID(?)`,
		projectID, session).Scan(&stream); err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{{
		ProjectID: otherProject, OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: stream, DistinctID: subject,
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert twin: %v", err)
	}
	twinKey := recordings.ChunkKey(at, otherProject, session, stream, 0)
	if err := store.Put(ctx, twinKey, []byte("twin")); err != nil {
		t.Fatalf("put twin: %v", err)
	}

	svc := profiles.NewService(pg.PgW, ch.Conn, natsClient).WithRecordings(store)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectID, subject, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := svc.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("ExecuteErasure: %v", err)
	}
	if _, err := store.Get(ctx, key); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("the subject's chunk: Get err = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, twinKey); err != nil {
		t.Errorf("the other project's chunk: %v, want kept", err)
	}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		if n := recordingRows(t, ch, table, otherProject, session); n == 0 {
			t.Errorf("%s lost the other project's session", table)
		}
	}
}

// A chunk stored but not yet indexed (its index record still queued, or dead
// lettered) has no row to lead to it, so the erasure finds its session through
// the subject's events instead. The session started on an earlier UTC day than
// its first event, as Upload allows, and its object goes all the same; another
// person's unindexed session stays.
func TestErasureDeletesUnindexedRecordingObjects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	store := testutil.SetupS3(t).Store
	natsClient := newNATS(t)
	projectID := seedProject(t, ctx, pg)
	firstEvent := time.Now().UTC().Truncate(24 * time.Hour).Add(-24*time.Hour + 30*time.Minute)
	sessionStart := firstEvent.Add(-time.Hour) // the UTC day before the first event

	const subject, otherID = "rec-unindexed@example.com", "someone-else"
	keys := map[string]string{}
	for _, id := range []string{subject, otherID} {
		session, stream := uuid.NewString(), uuid.NewString()
		for _, at := range []time.Time{firstEvent, firstEvent.Add(20 * time.Minute)} {
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, id, "page_view", session,
				map[string]string{}, map[string]string{}, at)
		}
		keys[id] = recordings.ChunkKey(sessionStart, projectID, session, stream, 0)
		if err := store.Put(ctx, keys[id], []byte("chunk")); err != nil {
			t.Fatalf("put chunk: %v", err)
		}
	}

	svc := profiles.NewService(pg.PgW, ch.Conn, natsClient).WithRecordings(store)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectID, subject, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := svc.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("ExecuteErasure: %v", err)
	}
	if _, err := store.Get(ctx, keys[subject]); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("the subject's unindexed chunk: Get err = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, keys[otherID]); err != nil {
		t.Errorf("another person's unindexed chunk: %v, want kept", err)
	}
}

// A subject whose sessions show only in their events may never have recorded, so
// a deployment without file storage still completes their erasure.
func TestErasureWithoutFileStorageCompletesForEventSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	natsClient := newNATS(t)
	projectID := seedProject(t, ctx, pg)

	const subject = "rec-events-only@example.com"
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, subject, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, time.Now().UTC())

	bare := profiles.NewService(pg.PgW, ch.Conn, natsClient)
	requestID, _, err := bare.RequestErasureByExternalID(ctx, projectID, subject, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := bare.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("ExecuteErasure without file storage: %v", err)
	}
}
