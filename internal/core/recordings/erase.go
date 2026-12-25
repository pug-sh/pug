package recordings

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// Kept is how long recordings are kept, on every deployment: retention drops a
// session day once it is this old.
const Kept = 30 * 24 * time.Hour

// SessionTables are the ClickHouse tables holding a recorded session's rows, each
// partitioned by the session's start day and keyed by (project_id, session_id).
// recording_chunks comes last: a delete that failed part way is found again by its
// rows, which alone hold every distinct id.
var SessionTables = []string{"recording_sessions", "recording_chunks"}

// EraseSession deletes one session's recording: its objects under its start day,
// then its rows, so a failure part way leaves rows that lead a retry back to it. A
// nil store skips the objects. The row deletes wait for the mutation, as an
// erasure's must.
func EraseSession(ctx context.Context, ch driver.Conn, store Store, projectID, sessionID string, day time.Time) error {
	if store != nil {
		prefix, err := s3store.SessionPrefix(day, projectID, sessionID)
		if err != nil {
			return fmt.Errorf("recordings: name session %s: %w", sessionID, err)
		}
		if _, err := store.DeletePrefix(ctx, prefix); err != nil {
			return fmt.Errorf("recordings: delete objects of session %s: %w", sessionID, err)
		}
	}
	for _, table := range SessionTables {
		if err := ch.Exec(ctx, "ALTER TABLE "+table+" DELETE WHERE project_id = ? AND session_id = toUUID(?) SETTINGS mutations_sync = 1",
			projectID, sessionID); err != nil {
			return fmt.Errorf("recordings: delete %s rows of session %s: %w", table, sessionID, err)
		}
	}
	return nil
}
