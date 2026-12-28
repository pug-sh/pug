package demo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/slogx"
)

// lockClass is the first number of the demo's advisory lock. The jobs' locks have one number, and the ones in sqlc's queries that have two
// begin with "pug1" to "pug3".
const lockClass = 1886742324 // "pug4"

const (
	// checkTimeout is how long a check of the lock waits for Postgres.
	checkTimeout = 10 * time.Second
	// checkEvery is how often hold checks the lock.
	checkEvery = 5 * time.Second
	// stepTime is how long one step of writing the demo may take. ClickHouse gives up on its insert 5 seconds after that at the latest,
	// since that is what the driver allows it beyond a deadline.
	stepTime = 30 * time.Second
	// settleTime is how long after the lock was taken an insert of whoever had it before can still arrive, with 5 seconds to spare.
	settleTime = stepTime + 10*time.Second
)

var (
	// ErrBusy is TakeLock's answer while somebody else writes the demo.
	ErrBusy    = errors.New("another process is writing the demo: a `pug worker demo`, `pug dev` or `pug seed`")
	errDeleted = errors.New("the demo's project was deleted")
)

// Lock lets one process at a time write the demo. Two would store the same events twice, since each asks only once what is there. A build
// can take hours, so the lock lasts as long as a connection of its own does, not one transaction as the jobs' locks do. That rules out a
// pooler in transaction mode between here and Postgres. A build writes its progress, the goals and the owner's notes through that
// connection too, so that fails once the lock is lost. ClickHouse knows nothing of the lock, so there step and settle keep two holders
// apart.
type Lock struct {
	conn         *pgx.Conn
	taken        time.Time
	step, settle time.Duration // stepTime and settleTime, unless a test says otherwise
}

// TakeLock takes the lock, or returns ErrBusy.
func TakeLock(ctx context.Context, pg *pgxpool.Pool) (*Lock, error) {
	cfg := pg.Config().ConnConfig
	cfg.Tracer = nil // it would trace a check every few seconds
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect for the demo's lock: %w", err)
	}
	l := &Lock{conn: conn, step: stepTime, settle: settleTime}
	// Postgres mustn't end a connection that is only idle. One whose machine is gone ends within two minutes, and the lock with it.
	if _, err := conn.Exec(ctx, `SET idle_session_timeout = 0; SET tcp_keepalives_idle = 60; SET tcp_keepalives_interval = 10;
		SET tcp_keepalives_count = 6`); err != nil {
		l.Close(ctx)
		return nil, fmt.Errorf("prepare the demo's lock: %w", err)
	}
	var taken bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, 0)", lockClass).Scan(&taken); err != nil {
		l.Close(ctx)
		return nil, fmt.Errorf("take the demo's lock: %w", err)
	}
	if !taken {
		l.Close(ctx)
		return nil, ErrBusy
	}
	l.taken = time.Now()
	return l, nil
}

// check returns an error once the connection is gone, and the lock with it, or once the demo's project is.
func (l *Lock) check(ctx context.Context, projectID string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	var live bool
	if err := l.conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1 AND deletion_time IS NULL)", projectID).
		Scan(&live); err != nil {
		return fmt.Errorf("check the demo's lock: %w", err)
	}
	if !live {
		return errDeleted
	}
	return nil
}

// hold runs run, which goes on until its context is done, and ends it once the lock is lost or the demo's project is gone. That is its
// error then.
func (l *Lock) hold(ctx context.Context, projectID string, run func(context.Context) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return run(ctx) })
	g.Go(func() error {
		for pause(ctx, checkEvery) == nil {
			if err := l.check(ctx, projectID); err != nil {
				return err
			}
		}
		return nil
	})
	return g.Wait()
}

// withoutReleases runs fn while the releases job doesn't, for whose pass it waits. After an error the lock is of no more use.
func (l *Lock) withoutReleases(ctx context.Context, fn func() error) error {
	if _, err := l.conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(cron.LockReleases)); err != nil {
		return fmt.Errorf("wait for the releases job: %w", err)
	}
	if err := fn(); err != nil {
		return err
	}
	if _, err := l.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", int64(cron.LockReleases)); err != nil {
		return fmt.Errorf("let the releases job run again: %w", err)
	}
	return nil
}

// Close gives the lock back, also when ctx is done.
func (l *Lock) Close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	defer cancel()
	if err := l.conn.Close(ctx); err != nil {
		slog.WarnContext(ctx, "failed to close the connection of the demo's lock", slogx.Error(err))
	}
}
