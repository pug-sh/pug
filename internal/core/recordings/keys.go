// Package recordings is session replay's core: what a recorded session's
// chunks leave in ClickHouse and file storage, and how it is erased.
package recordings

import (
	"context"
	"io"
	"time"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// Store is session replay's file storage, implemented by s3store.Store.
type Store interface {
	Put(ctx context.Context, key string, body io.ReadSeeker) error
	Get(ctx context.Context, key string, offset, length int64) ([]byte, error)
	ListDays(ctx context.Context) ([]time.Time, error)
	DeletePrefix(ctx context.Context, prefix s3store.Prefix) (int, error)
}
