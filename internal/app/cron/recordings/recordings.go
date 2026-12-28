// Package recordings runs one pass over the session replay chunks waiting in NATS: it saves them to
// file storage and ClickHouse, then returns. Scheduling is the deployment's job (a k8s CronJob).
package recordings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
)

// passTimeout ends a pass that hangs. One with a lot to save may outlast the 5 minutes to the next
// run, which then finds the lock held and does nothing.
const passTimeout = 30 * time.Minute

// Run saves once and returns. The error is the CronJob's exit code; lock contention
// is not a failure, and neither is a deployment without file storage.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/recordings").Start(ctx, "recordings.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var storeCfg s3store.Config
	if err := envconfig.Process(ctx, &storeCfg); err != nil {
		return setupFailed(ctx, "storage config", err)
	}
	store, err := s3store.New(ctx, storeCfg)
	if err != nil {
		return setupFailed(ctx, "storage", err)
	}
	if store == nil {
		slog.InfoContext(ctx, "no recording file storage is configured; nothing to do")
		return nil
	}

	var saveCfg corerecordings.SaveConfig
	if err := envconfig.Process(ctx, &saveCfg); err != nil {
		return setupFailed(ctx, "batch limits", err)
	}
	if saveCfg.BatchMaxBytes <= 0 || saveCfg.BatchMaxChunks <= 0 {
		return setupFailed(ctx, "batch limits", errors.New("PUG_RECORDINGS_BATCH_MAX_BYTES and PUG_RECORDINGS_BATCH_MAX_CHUNKS must be above 0"))
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("recordings setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	ch, err := chdb.NewWriterPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("recordings setup: clickhouse writer pool: %w", err) // The pool recorded it.
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	nc, err := natsdeps.New(ctx)
	if err != nil {
		return setupFailed(ctx, "nats", err)
	}
	defer nc.Close()

	saver := corerecordings.NewSaver(nc.GetJetStream(), ch, store, dbread.New(pgW), dbwrite.New(pgW), saveCfg)
	if err := cron.WithLock(ctx, pgW, cron.JobRecordings, saver.Run); err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the recordings lock; nothing to do")
			return nil
		}
		// Each step recorded its own error, on this span: the pass starts no other.
		slog.ErrorContext(ctx, "recordings pass failed", slogx.Error(err)) // puglint:exempt (each step recorded its error on this span)
		return err
	}
	return nil
}

// setupFailed reports a dependency that would not come up. Wrapped so main's
// stderr line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("recordings setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "recordings setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
