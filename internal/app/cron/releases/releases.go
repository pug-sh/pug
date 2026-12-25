// Package releases runs one pass that looks for new versions of the projects'
// websites and apps, then returns (docs/architecture/releases.md). Scheduling is
// the deployment's job (a k8s CronJob).
package releases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	corereleases "github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
)

// passTimeout bounds one pass. The lock is held throughout, so a hang would turn
// every later run into a green no-op. It ends before the next 15-minute run.
const passTimeout = 10 * time.Minute

// config is the job's switch. Off, no site is asked for anything.
type config struct {
	Enabled bool `env:"PUG_RELEASE_READER_ENABLED,default=false"`
}

// Run looks for new versions once and returns. The error is the CronJob's exit
// code; lock contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/releases").Start(ctx, "releases.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "releases config", err)
	}
	if !cfg.Enabled {
		slog.InfoContext(ctx, "PUG_RELEASE_READER_ENABLED is off, so this pass looks for no new versions")
		return nil
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("releases pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	// The pass only reads ClickHouse.
	ch, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("releases pass setup: clickhouse reader pool: %w", err) // The pool recorded it.
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	svc := corereleases.NewService(ch, pgW)
	err = cron.WithLock(ctx, pgW, cron.JobReleases, func(ctx context.Context) error {
		_, err := svc.Pass(ctx, time.Now().UTC())
		return err
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the releases lock; nothing to do")
			return nil
		}
		// Each step recorded its own error; this marks the pass's root span.
		slog.ErrorContext(ctx, "releases pass failed", slogx.Error(err))
		telemetry.RecordErrorOnSpan(span, err)
		return err
	}
	return nil
}

// setupFailed reports config that would not load. Wrapped so main's stderr
// line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("releases pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "releases pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
