// Package purge erases what a deleted project stored.
package purge

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/core/recordings"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

type Service struct {
	ch    *chdb.Conn
	pgW   *pgxpool.Pool
	read  *dbread.Queries
	write *dbwrite.Queries
	usage *coreusage.Service
	// recordings is session replay's file storage; nil when none is configured.
	recordings recordings.Store
}

// NewService reads through the writer pool too, so each step sees the last one's
// writes.
func NewService(pgW *pgxpool.Pool, ch *chdb.Conn) *Service {
	return &Service{
		ch:    ch,
		pgW:   pgW,
		read:  dbread.New(pgW),
		write: dbwrite.New(pgW),
		usage: coreusage.NewService(pgW, pgW).WithClickHouse(ch),
	}
}

// WithRecordings returns the service deleting a project's recording objects from
// store too. Without it, a deletion keeps a project's recordings and waits, with
// ErrNoRecordingStore as its error.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}
