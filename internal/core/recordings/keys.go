// Package recordings is session replay's core: how chunks wait, are saved, counted,
// read and erased. Package eligibility decides who may record.
package recordings

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// Store is session replay's file storage, implemented by s3store.Store.
type Store interface {
	Put(ctx context.Context, key string, body io.ReadSeeker) error
	Get(ctx context.Context, key string, offset, length int64) ([]byte, error)
	ListDays(ctx context.Context) ([]time.Time, error)
	ListProjects(ctx context.Context, day time.Time) ([]string, error)
	DeletePrefix(ctx context.Context, prefix s3store.Prefix) (int, error)
}

// objectName names the file of a session's chunks in one batch, inside the session's
// folder: the NATS number and arrival time of the first of them. A repeat of the batch
// gives the same name. The time is there because the numbers restart with the stream.
func objectName(folder s3store.Prefix, first uint64, at time.Time) string {
	return fmt.Sprintf("%s%d-%d.gz", folder, first, at.UnixMilli())
}
