// Package notes runs one notes pass: it writes chart notes about each
// project's own traffic, then returns (docs/architecture/notes-pass.md).
// Scheduling is the deployment's job (a k8s CronJob).
package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	corenotes "github.com/pug-sh/pug/internal/core/notes"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
)

// passTimeout bounds one pass. The lock is held throughout, so a hang would turn
// every later run into a green no-op. It ends before the next 5-minute run.
const passTimeout = 3 * time.Minute

// Run writes notes once and returns. The error is the CronJob's exit code; lock
// contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/notes").Start(ctx, "notes.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg corenotes.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "notes config", err)
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return setupFailed(ctx, "postgres writer pool", err)
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	// The pass only reads ClickHouse.
	ch, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return setupFailed(ctx, "clickhouse reader pool", err)
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	svc := corenotes.NewService(ch, pgW, coreannotations.NewService(pgW), cfg)
	err = cron.WithLock(ctx, pgW, cron.JobNotes, func(ctx context.Context) error {
		_, err := svc.Pass(ctx, time.Now().UTC())
		return err
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the notes lock; nothing to do")
			return nil
		}
		// Each step recorded its own error; this marks the pass's root span.
		slog.ErrorContext(ctx, "notes pass failed", slogx.Error(err))
		telemetry.RecordErrorOnSpan(span, err)
		return err
	}
	return nil
}

// setupFailed reports a dependency that would not come up. Wrapped so main's
// stderr line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("notes pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "notes pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
