package recordings

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"golang.org/x/sync/errgroup"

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

// EraseMarker names the deletes of recordings' rows in system.mutations.
const EraseMarker = "'erasure:recordings' != ''"

const (
	foldersAtOnce = 16
	// sessionsPerDelete keeps one delete's text inside ClickHouse's max_query_size.
	sessionsPerDelete = 1000
)

// Session is one session's recording. Day is the UTC day its files are under.
type Session struct {
	ProjectID, ID string
	Day           time.Time
}

// EraseSessions deletes sessions' files, then queues the deletes of their rows, which lead a retry
// back to files this failed to delete. It returns how many files it deleted.
func EraseSessions(ctx context.Context, ch driver.Conn, store Store, sessions []Session) (int64, error) {
	return erase(ctx, ch, store, sessions, SessionTables)
}

// EraseSummaries is EraseSessions without the rows of recording_chunks, which lead a later pass
// back to the sessions while their summaries aren't gone.
func EraseSummaries(ctx context.Context, ch driver.Conn, store Store, sessions []Session) (int64, error) {
	return erase(ctx, ch, store, sessions, []string{"recording_sessions"})
}

func erase(ctx context.Context, ch driver.Conn, store Store, sessions []Session, tables []string) (int64, error) {
	var files atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(foldersAtOnce)
	for _, s := range sessions {
		g.Go(func() error {
			folder, err := s3store.SessionPrefix(s.Day, s.ProjectID, s.ID)
			if err != nil {
				return err
			}
			n, err := store.DeletePrefix(gctx, folder)
			files.Add(int64(n))
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return files.Load(), fmt.Errorf("recordings: delete the files of sessions: %w", err)
	}
	for _, table := range tables {
		for run := range slices.Chunk(sessions, sessionsPerDelete) {
			args := make([]any, 0, 2*len(run))
			for _, s := range run {
				args = append(args, s.ProjectID, s.ID)
			}
			q := "ALTER TABLE " + table + " DELETE WHERE (project_id, session_id) IN (" +
				strings.TrimSuffix(strings.Repeat("(?, toUUID(?)), ", len(run)), ", ") +
				") AND " + EraseMarker + " SETTINGS mutations_sync = 0"
			if err := ch.Exec(ctx, q, args...); err != nil {
				return files.Load(), fmt.Errorf("recordings: queue a delete of %s rows: %w", table, err)
			}
		}
	}
	return files.Load(), nil
}
