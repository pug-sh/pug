package erasure

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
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

	freezeLimit int           // the most requests a pass freezes
	fullAt      int           // unfinished mutations on a table at which no batch forms
	lim         limits        // what a statement and a batch may hold, which also bounds each read
	newID       func() string // a new batch's id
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
		fullAt:      100,
		lim:         defaultLimits,
		newID:       func() string { return xid.New().String() },
	}
}

// inTx runs fn in one Postgres transaction, and commits it unless fn fails. It logs a failure to
// begin, roll back or commit what, with log's attributes; fn logs its own failures.
func (s *Service) inTx(ctx context.Context, what string, log []any, fn func(*dbwrite.Queries) error) error {
	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to begin "+what, append(log, slogx.Error(err))...)
		telemetry.RecordError(ctx, err)
		return err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			slog.ErrorContext(ctx, "failed to roll back "+what, append(log, slogx.Error(err))...)
			telemetry.RecordError(ctx, err)
		}
	}()
	if err := fn(s.write.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to commit "+what, append(log, slogx.Error(err))...)
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

// Pass moves every open erase request on once, as if at now: it reads ClickHouse's mutations,
// checks the requests in batches, freezes pending requests, queues the deletes of frozen ones, and
// mails the admins of the orgs whose requests completed. A failed read of the mutations skips the
// check and the queue. The mail runs whatever the steps before it returned.
func (s *Service) Pass(ctx context.Context, now time.Time) error {
	m, err := s.readMutations(ctx)
	errs := []error{err}
	if err == nil {
		errs = append(errs, s.check(ctx, m, now))
	}
	errs = append(errs, s.freeze(ctx))
	if err == nil {
		errs = append(errs, s.queue(ctx, m))
	}
	errs = append(errs, s.mail(ctx))
	return errors.Join(errs...)
}
