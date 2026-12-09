package server

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// rollup30mUsable reports whether insights may read the 30-minute rollup: the
// setting is on and `pug clickhouse rebuild-rollup` has built it. Migration 018
// creates only the table, so on a database that never ran the rebuild, rollup
// reads would chart nothing. The server then warns and routes as with the
// setting off, until a restart after the rebuild.
func rollup30mUsable(ctx context.Context, enabled bool, built func(context.Context) (bool, error)) bool {
	if !enabled {
		return false
	}
	ok, err := built(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "cannot tell whether the 30-minute rollup is built; serving insights without it", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return false
	}
	if !ok {
		slog.WarnContext(ctx, "PUG_ROLLUP_30M_ENABLED is on but the 30-minute rollup is not built; serving insights without it until a restart after pug clickhouse rebuild-rollup")
	}
	return ok
}
