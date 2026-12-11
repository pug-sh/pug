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
var SessionTables = []string{"recording_chunks", "recording_sessions"}

// maxSearchDays bounds SessionSearchDays, so a session whose events claim to span
// months costs a few listings, not hundreds.
const maxSearchDays = 7

// SessionSearchDays are the UTC days a session's objects may be under, given only
// its events' first and last occur_time: its objects sit under the UTC day the
// session started, which the events don't hold. Upload takes a start up to 48
// hours old, so the days run from two before the first event's to the last
// event's, at most maxSearchDays of them.
func SessionSearchDays(first, last time.Time) []time.Time {
	from := utcDay(first).AddDate(0, 0, -2)
	to := utcDay(last)
	var out []time.Time
	for d := from; !d.After(to) && len(out) < maxSearchDays; d = d.AddDate(0, 0, 1) {
		out = append(out, d)
	}
	return out
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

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
