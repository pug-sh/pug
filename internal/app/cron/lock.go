package cron

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// ErrLockHeld means another pass holds the job's lock and this one did nothing.
// Not a failed pass: whoever holds it is doing the work, and a caller driving a
// CronJob should map this to exit 0. It is a distinct value rather than a nil so
// that "skipped" and "ran" are tellable apart: every pass returning nil looks
// identical whether the job is healthy or its lock has been wedged for a day.
var ErrLockHeld = errors.New("cron: another pass holds the job lock")

// ErrPoolTooSmall means the job's pool can't hold its lock and run its pass at
// once: the lock's transaction keeps one connection for the whole pass, and the
// pass queries through the same pool, so with one connection its first query
// would wait until the job's timeout.
var ErrPoolTooSmall = errors.New("cron: the Postgres pool needs at least two connections, one for the job's lock and one for its pass")

// WithLock runs fn holding job's lock, so a pass that overruns its schedule
// cannot double up with the next one. Contention returns ErrLockHeld, and a pool
// of fewer than two connections ErrPoolTooSmall, before the lock is tried. See
// docs/architecture/usage.md section 4 for why the lock is transaction-scoped,
// and for the one setting that can drop it mid-pass.
func WithLock(ctx context.Context, pgW *pgxpool.Pool, job Job, fn func(context.Context) error) (err error) {
	if n := pgW.Config().MaxConns; n < 2 {
		err = fmt.Errorf("%w: pool_max_conns is %d", ErrPoolTooSmall, n)
		slog.ErrorContext(ctx, "the cron job's Postgres pool is too small to hold its lock and run its pass",
			slog.String("job", job.Name), slog.Int("max_conns", int(n)), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	tx, err := pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to begin the cron lock tx", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	// The tx sits idle for the whole pass, so an idle_in_transaction_session_timeout
	// can kill it and drop the lock while fn still runs. Joining the rollback error
	// is what makes that a failed pass rather than a log line.
	defer func() {
		rollbackErr := tx.Rollback(ctx)
		if rollbackErr == nil || errors.Is(rollbackErr, pgx.ErrTxClosed) || errors.Is(rollbackErr, context.Canceled) {
			return
		}
		slog.ErrorContext(ctx, "failed rolling back the cron lock tx", slogx.Error(rollbackErr))
		telemetry.RecordError(ctx, rollbackErr)
		err = errors.Join(err, rollbackErr)
	}()

	// The tx holds the lock while doing nothing, which is exactly what a non-zero
	// idle_in_transaction_session_timeout kills, and several managed Postgres
	// providers ship one. Disabling it for this transaction only (SET LOCAL reverts
	// when the connection returns to the pool) is what makes "cannot double-meter"
	// true for the pass's whole duration rather than only until the timeout fires.
	// The rollback handler above stays as the backstop for whatever else can drop
	// the connection.
	if _, err := tx.Exec(ctx, "set local idle_in_transaction_session_timeout = 0"); err != nil {
		slog.ErrorContext(ctx, "failed to disable the idle-in-transaction timeout for the cron lock",
			slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}

	acquired, err := dbwrite.New(tx).TryCronLock(ctx, int64(job.Key))
	if err != nil {
		slog.ErrorContext(ctx, "failed to take the cron lock", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	if !acquired {
		slog.WarnContext(ctx, "another pass holds the cron lock; skipping",
			slog.String("job", job.Name), slog.Int64("lock_key", int64(job.Key)))
		return ErrLockHeld
	}

	// fn writes through its own pool, not this tx: the lock is a mutual-exclusion
	// token, not a unit of work.
	return fn(ctx)
}
