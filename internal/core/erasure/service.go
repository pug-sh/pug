package erasure

import (
	"context"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// Publisher publishes a message to a NATS subject.
type Publisher interface {
	Publish(ctx context.Context, subject string, data []byte) error
}

// Service runs the erasure pass.
type Service struct {
	ch    driver.Conn
	pgW   *pgxpool.Pool
	read  *dbread.Queries
	write *dbwrite.Queries
	pub   Publisher

	freezeLimit int    // the most requests a pass freezes
	lim         limits // what a statement and a batch may hold, which also bounds each read
}

// NewService reads through the writer pool too, so each step sees the last one's writes.
func NewService(pgW *pgxpool.Pool, ch driver.Conn, pub Publisher) *Service {
	return &Service{
		ch:          ch,
		pgW:         pgW,
		read:        dbread.New(pgW),
		write:       dbwrite.New(pgW),
		pub:         pub,
		freezeLimit: 1000,
		lim:         defaultLimits,
	}
}

// Pass moves every open erase request on once.
func (s *Service) Pass(ctx context.Context, now time.Time) error {
	return s.freeze(ctx)
}
