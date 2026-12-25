package purge_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/recordings"
)

// The last count of a deleted project keeps its recordings too: they are usage
// the org was billed for, and nothing can meter them once the project is gone.
func TestPurgeFreezeKeepsRecordingCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	doomed := f.seedProject(t, "Doomed")
	at := eventDay.Add(2 * time.Hour)
	for _, platform := range []string{"web", "web", "app"} {
		if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
			ProjectID: doomed, OrgID: f.orgID, SessionDay: eventDay, SessionID: uuid.NewString(), StreamID: uuid.NewString(),
			DistinctID: "user-2", SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
			Platform: platform, Trigger: "share", Counted: 1, ReceivedAt: at,
		}}); err != nil {
			t.Fatalf("insert recording: %v", err)
		}
	}
	f.delete(t, doomed, requestedAt)
	f.pass(t, requestedAt.Add(time.Hour))

	var web, app int64
	if err := f.pg.PgRO.QueryRow(t.Context(),
		"select web_recording_count, app_recording_count from usage_daily where project_id = $1 and day = $2",
		doomed, eventDay).Scan(&web, &app); err != nil {
		t.Fatalf("read frozen usage: %v", err)
	}
	if web != 2 || app != 1 {
		t.Errorf("frozen recordings = %d web, %d app; want 2, 1", web, app)
	}
}
