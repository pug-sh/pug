package server

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// rollup30mUsable reports whether insights may read the 30-minute rollup: the
// setting is on and a build has finished. Migration 019 builds it, so it is
// missing only before `pug migrate` has run 019, or while a build runs or after
// one was cut off; rollup reads would then chart partial numbers or nothing. The
// server warns and routes as with the setting off, until a restart after a build
// finishes.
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
		slog.WarnContext(ctx, "PUG_ROLLUP_30M_ENABLED is on but the 30-minute rollup is not built; serving insights without it until a restart after pug migrate builds it")
	}
	return ok
}
