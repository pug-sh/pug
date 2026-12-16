package rollup30m

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
)

// DropLeftCopy drops the copy and the copy's view that a rebuild left, as a
// rebuild's step 2 does: the view first (dropCopy), and the table with SYNC,
// since no reader holds a copy a run left. A rebuild leaves them where its own
// cleanup (dropLeftCopy) failed or ran without the lock, or never ran, as when
// its process was killed. Once it swapped, the copy's name holds the old table,
// with every row the rebuild left out, values erased since included, and rows
// a purge waits on. It reads first whether either exists, and takes the
// rollup's lock only then, so where none does it changes nothing. While
// another run holds the lock the copy may be that run's, so it refuses with
// ErrBuildRunning and leaves it. It returns its errors unlogged, and logs a
// drop. All of it, the read included, goes under ctx with its deadline hidden
// (withoutDeadline), as a run does: a caller's deadline would reach ClickHouse
// as a max_execution_time that a profile capping or fixing it refuses.
func (r *Rollup) DropLeftCopy(ctx context.Context, db *sql.DB) error {
	ctx = withoutDeadline(ctx)
	next := r.next()
	var n uint64
	if err := db.QueryRowContext(ctx,
		"SELECT count() FROM system.tables WHERE database = currentDatabase() AND name IN (?, ?)", next.table, next.view).Scan(&n); err != nil {
		return fmt.Errorf("look up %s and %s: %w", next.table, next.view, err)
	}
	if n == 0 {
		return nil
	}
	if err := r.run(ctx, db, "cleanup", func(ctx context.Context, c *sql.Conn, l *runLock) error {
		if err := l.held(ctx); err != nil {
			return err
		}
		return dropCopy(ctx, c, next, true)
	}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "dropped the copy of "+r.label+" and its view, which a rebuild left",
		slog.String("table", next.table), slog.String("view", next.view))
	return nil
}
