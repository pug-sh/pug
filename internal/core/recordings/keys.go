// Package recordings is session replay's core: where recording chunks are stored,
// how they are indexed and counted, and who may record.
package recordings

import (
	"context"
	"strconv"
	"time"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// Store is session replay's file storage, implemented by s3store.Store.
type Store interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	ListDays(ctx context.Context) ([]time.Time, error)
	DeletePrefix(ctx context.Context, prefix s3store.Prefix) (int, error)
}

// ChunkKey names one uploaded chunk's object:
// recordings/<yyyy-mm-dd>/<project_id>/<session_id>/<stream_id>/<seq>.gz, inside
// the folder s3store.SessionPrefix names. The day is the session's start in UTC,
// so every chunk of a session shares it, even across midnight.
func ChunkKey(sessionStart time.Time, projectID, sessionID, streamID string, seq uint32) string {
	return "recordings/" + sessionStart.UTC().Format(time.DateOnly) + "/" + projectID + "/" + sessionID + "/" +
		streamID + "/" + strconv.FormatUint(uint64(seq), 10) + ".gz"
}
