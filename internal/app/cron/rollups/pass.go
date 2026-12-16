package rollups

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// taskRebuild is the cron_state task that holds the listing time of the last run
// that cleared anything.
const taskRebuild cron.Task = "rebuild"

// markTimeout bounds the marking and the stamp when the pass's context ended
// after the last rollup swapped its copy in: the rebuilds cleared the listed
// requests, and a later run would rebuild both again to mark them.
const markTimeout = 30 * time.Second

// errOverdue fails a run while a listed request has waited past overdueAfter.
var errOverdue = errors.New("erasure requests have waited past their bound for the rollups' rebuild")

// rebuilder rebuilds one rollup by swapping a copy in, and drops a copy a
// rebuild left. *rollup30m.Rollup is one; tests stand in for it.
type rebuilder interface {
	Rebuild(ctx context.Context, db *sql.DB, opts rollup30m.Options) error
	DropLeftCopy(ctx context.Context, db *sql.DB) error
	Table() string
	CopyTable() string
}

// pass is one run: it drops the copies a rebuild left, lists the completed
// erasures whose values may still be in the 30-minute rollups, rebuilds every
// rollup when due, and marks the listed requests once each rollup's live table
// is a copy built after the listing (docs/architecture/rollup-erasure.md).
type pass struct {
	read     *dbread.Queries
	write    *dbwrite.Queries
	state    *cron.State
	ch       *sql.DB
	rollups  []rebuilder
	opts     rollup30m.Options
	interval time.Duration
}

// run is one pass. It fails while a listed request is still waiting past its
// bound, or a copy a rebuild left won't drop, whatever else it did.
func (p *pass) run(ctx context.Context) error {
	errs := p.dropLeftCopies(ctx)
	rows, err := p.read.ListEraseRequestsAwaitingRollups(ctx)
	if err != nil {
		err = fmt.Errorf("list the erasures waiting on the rollups: %w", err)
		slog.ErrorContext(ctx, "listing the erasures waiting on the 30-minute rollups failed", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return errors.Join(append(errs, err)...)
	}
	if len(rows) == 0 {
		slog.InfoContext(ctx, "no erasure waits on the 30-minute rollups")
		return errors.Join(errs...)
	}
	listedAt := rows[0].ListedAt.Time
	waiting := make([]waitingRequest, len(rows))
	for i, r := range rows {
		waiting[i] = waitingRequest{id: r.ID, completedAt: r.CompletedAt.Time}
	}
	last, err := p.state.LastRun(ctx, taskRebuild)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	if !due(listedAt, last, p.interval) {
		slog.InfoContext(ctx, "erasures wait on the 30-minute rollups until the next rebuild is due",
			slog.Int("waiting", len(waiting)), slog.Time("next_due", nextDue(last, p.interval)))
	} else {
		slog.InfoContext(ctx, "rebuilding the 30-minute rollups for the waiting erasures", slog.Int("waiting", len(waiting)))
		live, err := p.rebuild(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		if live {
			marked, err := p.mark(ctx, waiting, listedAt)
			if err != nil {
				errs = append(errs, err)
			}
			if marked {
				waiting = nil
			}
		}
	}

	if late := overdue(listedAt, waiting, p.interval); len(late) > 0 {
		slog.ErrorContext(ctx, "erasures have waited past their bound for the 30-minute rollups' rebuild",
			slog.Int("overdue", len(late)), slog.Time("oldest_completed_at", late[0].completedAt))
		telemetry.RecordError(ctx, errOverdue)
		errs = append(errs, errOverdue)
	}
	return errors.Join(errs...)
}

// dropLeftCopies drops each rollup's copy that a rebuild left, whatever waits:
// once a rebuild swapped, the copy's name holds the old table, with the values
// the rebuild cleared, and a purge waits on it. A copy whose lock another build
// holds stays until a later run, since it may be that build's. It returns the
// errors of the drops that failed, which fail every run until the copy goes.
func (p *pass) dropLeftCopies(ctx context.Context) []error {
	var errs []error
	for _, r := range p.rollups {
		err := r.DropLeftCopy(ctx, p.ch)
		switch {
		case err == nil:
		case errors.Is(err, rollup30m.ErrBuildRunning):
			slog.WarnContext(ctx, "left a copy a rebuild may have left, since another build holds the rollup's lock and may be using it; the next run tries again, and if no build is running, the lock is stale",
				slog.String("copy", r.CopyTable()), slogx.Error(err))
		default:
			// DropLeftCopy returns its errors unlogged.
			slog.ErrorContext(ctx, "dropping a copy a rebuild left failed; it keeps the values the rebuild cleared, and a purge waits on it",
				slog.String("copy", r.CopyTable()), slogx.Error(err))
			telemetry.RecordError(ctx, err)
			errs = append(errs, err)
		}
	}
	return errs
}

// rebuild rebuilds each rollup in turn. live reports whether each one's live
// table is a copy it built, though one that swapped its copy in and then stopped
// returns an error too.
func (p *pass) rebuild(ctx context.Context) (live bool, err error) {
	var errs []error
	for i, r := range p.rollups {
		rerr := r.Rebuild(ctx, p.ch, p.opts)
		switch {
		case rerr == nil:
		case errors.Is(rerr, rollup30m.ErrSwapped):
			// Rebuild logged and recorded it. The copy serves, so the next rollup
			// still rebuilds, unless the pass's context ended.
			errs = append(errs, rerr)
			if i < len(p.rollups)-1 && ctx.Err() != nil {
				return false, errors.Join(errs...)
			}
		case errors.Is(rerr, rollup30m.ErrBuildRunning):
			slog.WarnContext(ctx, "another build of a rollup is running; the next run tries again",
				slog.String("table", r.Table()), slogx.Error(rerr))
			return false, errors.Join(errs...)
		default:
			// Rebuild returns every other error unlogged.
			slog.ErrorContext(ctx, "rebuilding a rollup failed", slog.String("table", r.Table()), slogx.Error(rerr))
			telemetry.RecordError(ctx, rerr)
			return false, errors.Join(append(errs, rerr)...)
		}
	}
	return true, errors.Join(errs...)
}

// mark marks the listed requests, then stamps listedAt as the last rebuild's,
// on a context of their own when the pass's has ended. marked reports whether
// the requests were marked; a failed stamp leaves them marked.
func (p *pass) mark(ctx context.Context, waiting []waitingRequest, listedAt time.Time) (marked bool, err error) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
		defer cancel()
	}
	ids := make([]string, len(waiting))
	for i, w := range waiting {
		ids[i] = w.id
	}
	// A request whose project was purged since the listing is gone, so fewer
	// rows than ids is no failure.
	n, err := p.write.MarkEraseRequestsRollupsCleared(ctx, ids)
	if err != nil {
		err = fmt.Errorf("mark the erasures cleared from the rollups: %w", err)
		slog.ErrorContext(ctx, "marking the erasures cleared from the 30-minute rollups failed", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return false, err
	}
	slog.InfoContext(ctx, "cleared the waiting erasures from the 30-minute rollups", slog.Int64("marked", n))
	// MarkRun logs and records its own error.
	return true, p.state.MarkRun(ctx, taskRebuild, listedAt)
}
