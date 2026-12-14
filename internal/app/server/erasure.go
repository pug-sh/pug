package server

import (
	"context"
	"errors"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// warnStalledErasures reports erase requests left pending for over an hour. The
// erasure pass's own alerts cannot fire when nothing runs it.
func warnStalledErasures(ctx context.Context, hasStalled func(context.Context) (bool, error)) {
	found, err := hasStalled(ctx)
	if err == nil && found {
		err = errors.New("erasure requests have been pending for over an hour; check that pug cron erasure is scheduled and succeeding")
	}
	if err != nil {
		slog.ErrorContext(ctx, "erasure requests are not being carried out", slogx.Error(err))
		telemetry.RecordError(ctx, err)
	}
}
