// Package recordings is session replay's core: where recording chunks are stored,
// how they are indexed and counted, and who may record.
package recordings

import (
	"context"
	"strconv"
	"time"
)

// Store is session replay's file storage, implemented by s3store.Store.
type Store interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	ListDays(ctx context.Context) ([]time.Time, error)
	DeletePrefix(ctx context.Context, prefix string) (int, error)
}

// ChunkKey names one uploaded chunk's object:
// recordings/<yyyy-mm-dd>/<project_id>/<session_id>/<stream_id>/<seq>.gz. The day
// is the session's start in UTC, so every chunk of a session shares it, even
// across midnight.
func ChunkKey(sessionStart time.Time, projectID, sessionID, streamID string, seq uint32) string {
	return SessionPrefix(sessionStart, projectID, sessionID) + streamID + "/" + strconv.FormatUint(uint64(seq), 10) + ".gz"
}

// DayPrefix is the folder holding every recording of one UTC day.
func DayPrefix(day time.Time) string {
	return "recordings/" + day.UTC().Format(time.DateOnly) + "/"
}

// ProjectDayPrefix is the folder holding one project's recordings of one UTC day.
func ProjectDayPrefix(day time.Time, projectID string) string {
	return DayPrefix(day) + projectID + "/"
}

// SessionPrefix is the folder holding one session's chunks.
func SessionPrefix(day time.Time, projectID, sessionID string) string {
	return ProjectDayPrefix(day, projectID) + sessionID + "/"
}
