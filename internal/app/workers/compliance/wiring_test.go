package compliance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/recordings"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// The service the worker runs deletes the subject's recording objects from the
// store it was given.
func TestWorkerServiceErasesRecordingObjects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	s3 := testutil.SetupS3(t)
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)
	nc, err := natsdeps.New(ctx)
	if err != nil {
		t.Fatalf("nats: %v", err)
	}
	t.Cleanup(nc.Close)

	orgID, projectID := xid.New().String(), xid.New().String()
	if _, err := pg.PgW.Exec(ctx, `INSERT INTO orgs (id, display_name) VALUES ($1, $2)`, orgID, "org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pg.PgW.Exec(ctx, `INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "project"); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	const subject = "wired@example.com"
	at := time.Now().UTC().Add(-time.Hour)
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, subject, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, at)
	session, stream := uuid.NewString(), uuid.NewString()
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: stream, DistinctID: subject,
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	key := recordings.ChunkKey(at, projectID, session, stream, 0)
	if err := s3.Store.Put(ctx, key, []byte("chunk")); err != nil {
		t.Fatalf("put: %v", err)
	}

	svc := newService(ctx, pg.PgW, ch.Conn, nc, s3.Store)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectID, subject, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if err := svc.ExecuteErasure(ctx, projectID, requestID); err != nil {
		t.Fatalf("ExecuteErasure: %v", err)
	}
	if _, err := s3.Store.Get(ctx, key); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("Get err = %v, want ErrNotFound", err)
	}
}
