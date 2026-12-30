package server

import (
	"context"
	"errors"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// warnStalledErasures reports erase requests left pending for over an hour. The
// erasure pass's own alerts cannot fire when nothing runs it. A read that fails is
// reported as a check that didn't run, not as a stall.
func warnStalledErasures(ctx context.Context, hasStalled func(context.Context) (bool, error)) {
	found, err := hasStalled(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to check for stalled erasure requests", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return
	}
	if !found {
		return
	}
	err = errors.New("erasure requests have been pending for over an hour; check that pug scheduler is running, or pug cron erasure scheduled, and that it succeeds")
	slog.ErrorContext(ctx, "erasure requests are not being carried out", slogx.Error(err))
	telemetry.RecordError(ctx, err)
}
