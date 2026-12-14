package migrations

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// upNumericRollup30mBuild builds the numeric rollup that 021 created empty: its
// view, and the backfill of every event before it
// (docs/architecture/numeric-rollup.md). As 019 does for the event rollup, it
// keeps a rollup already built and starts over one a build left unfinished, and
// refuses while a run killed outright holds the lock.
func upNumericRollup30mBuild(ctx context.Context, db *sql.DB) error {
	built, err := rollup30m.Numeric.Built(ctx, db)
	if err != nil {
		return err
	}
	if built {
		slog.InfoContext(ctx, "the 30-minute numeric rollup is already built")
		return nil
	}
	return rollup30m.Numeric.Build(ctx, db, rollup30m.Options{Truncate: true})
}

func downNumericRollup30mBuild(ctx context.Context, db *sql.DB) error {
	return rollup30m.Numeric.Drop(ctx, db)
}
