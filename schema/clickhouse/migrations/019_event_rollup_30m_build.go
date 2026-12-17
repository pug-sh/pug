package migrations

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// upEventRollup30mBuild builds the 30-minute rollup that 018 created empty: its
// view, and the backfill of every event before it (docs/architecture/utc-rollup.md).
// A rollup already built, by `pug clickhouse rebuild-rollup` or by an earlier
// run, is kept. A build left unfinished, by this migration or by the command, has
// no finished view, so it is started over, unless its run was killed outright and
// left its lock, which the build refuses until it is dropped
// (docs/architecture/numeric-rollup.md, section 3).
func upEventRollup30mBuild(ctx context.Context, db *sql.DB) error {
	built, err := rollup30m.Events.Built(ctx, db)
	if err != nil {
		return err
	}
	if built {
		slog.InfoContext(ctx, "the 30-minute rollup is already built")
		return nil
	}
	return rollup30m.Events.Build(ctx, db, rollup30m.Options{Truncate: true})
}

func downEventRollup30mBuild(ctx context.Context, db *sql.DB) error {
	return rollup30m.Events.Drop(ctx, db)
}
