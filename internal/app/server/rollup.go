package server

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// usableRollups reports whether insights may read the event rollup and the
// numeric rollup, each by rollupUsable over its own start check, which built
// runs.
func usableRollups(ctx context.Context, enabled bool, built func(context.Context, *rollup30m.Rollup) (bool, error)) (events, numeric bool) {
	check := func(r *rollup30m.Rollup) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) { return built(ctx, r) }
	}
	events = rollupUsable(ctx, enabled, "the 30-minute event rollup", check(rollup30m.Events))
	numeric = rollupUsable(ctx, enabled, "the 30-minute numeric rollup", check(rollup30m.Numeric))
	return events, numeric
}

// rollupUsable reports whether insights may read name, one of the 30-minute
// rollups: the setting is on and a build of it has finished. Its migration
// (019 for the event rollup, 022 for the numeric one) builds it, so it is
// missing only before `pug migrate` has run that migration, or while a build
// runs or after one was cut off; its reads would then chart partial numbers or
// nothing. The server warns and serves those insights as without it, until a
// restart after a build finishes. Its logs name the rollup in their rollup
// attribute.
func rollupUsable(ctx context.Context, enabled bool, name string, built func(context.Context) (bool, error)) bool {
	if !enabled {
		return false
	}
	ok, err := built(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "cannot tell whether a 30-minute rollup is built; serving insights without it",
			slog.String("rollup", name), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return false
	}
	if !ok {
		slog.WarnContext(ctx, "PUG_ROLLUP_30M_ENABLED is on but a 30-minute rollup is not built; serving insights without it until a restart after pug migrate builds it",
			slog.String("rollup", name))
	}
	return ok
}
