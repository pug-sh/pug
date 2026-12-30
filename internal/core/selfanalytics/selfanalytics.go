// Package selfanalytics tells one of pug's own projects about pug's customers, from the sign-up to a paid plan
// (docs/architecture/self-analytics.md). Without the project's id in the settings, it does nothing.
package selfanalytics

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// Config names the project that gets the events, one on this same server.
type Config struct {
	ProjectID string `env:"PUG_SELF_ANALYTICS_PROJECT_ID"`
}

func failed(ctx context.Context, op string, err error, attrs ...any) error {
	err = fmt.Errorf("self analytics: %s: %w", op, err)
	slog.ErrorContext(ctx, "self analytics step failed", append(attrs, slogx.Error(err))...)
	telemetry.RecordError(ctx, err)
	return err
}
