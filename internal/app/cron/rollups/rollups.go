// Package rollups runs one pass of the rollups job, then returns: while a
// completed erasure's values may still be in the 30-minute rollups, it rebuilds
// both from events once an interval has passed since a run last cleared any,
// and marks the requests it cleared (docs/architecture/rollup-erasure.md).
// Scheduling is the deployment's job (a k8s CronJob).
package rollups

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
)

// config is the job's settings.
type config struct {
	// Interval is the least time between the listings of two runs that clear
	// anything, less the tolerance.
	Interval time.Duration `env:"PUG_ROLLUPS_INTERVAL,default=720h"`
	// PassTimeout bounds one pass, both rebuilds included. The lock is held
	// throughout, so a hang would turn every later run into a green no-op.
	PassTimeout time.Duration `env:"PUG_ROLLUPS_PASS_TIMEOUT,default=4h"`
	// MaxMemoryUsage and MaxExecutionTime cap each month's INSERT of a rebuild's
	// backfill. Zero takes rollup30m's defaults.
	MaxMemoryUsage   uint64        `env:"PUG_ROLLUPS_MAX_MEMORY_USAGE"`
	MaxExecutionTime time.Duration `env:"PUG_ROLLUPS_MAX_EXECUTION_TIME"`
}

// checkVersion is the version check Run runs; tests swap it.
var checkVersion = chdb.CheckVersion

// Run runs one pass and returns. The error is the CronJob's exit code; lock
// contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/rollups").Start(ctx, "rollups.pass")
	defer span.End()

	var cfg config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "config", err)
	}
	if cfg.Interval <= tolerance {
		return setupFailed(ctx, "config",
			fmt.Errorf("PUG_ROLLUPS_INTERVAL is %s; it must be longer than the %s tolerance", cfg.Interval, tolerance))
	}
	if cfg.PassTimeout <= 0 {
		return setupFailed(ctx, "config", fmt.Errorf("PUG_ROLLUPS_PASS_TIMEOUT is %s; it must be positive", cfg.PassTimeout))
	}

	// The version read below goes under setup, not under the pass's deadline:
	// clickhouse-go would send that as max_execution_time, which a profile that
	// fixes the setting refuses, failing every run.
	setup := ctx
	ctx, cancel := context.WithTimeout(ctx, cfg.PassTimeout)
	defer cancel()

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return poolFailed(ctx, "postgres writer pool", err)
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	ch, err := chdb.OpenDB(&chCfg)
	if err != nil {
		return setupFailed(ctx, "clickhouse", err)
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()
	// OpenDB skips createConnection's version check, so the job runs it, as
	// rebuild-rollup does, before its pass drops or rebuilds anything.
	var version string
	if err := ch.QueryRowContext(setup, "SELECT version()").Scan(&version); err != nil {
		return setupFailed(ctx, "clickhouse version", err)
	}
	if err := checkVersion(ctx, version); err != nil {
		return setupFailed(ctx, "clickhouse version", err)
	}

	if err := cron.WithLock(ctx, pgW, cron.JobRollups, newPass(pgW, ch, cfg).run); err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the rollups lock; nothing to do")
			return nil
		}
		// Each step recorded its own error, on this span: the pass starts no other.
		slog.ErrorContext(ctx, "rollups pass failed", slogx.Error(err)) // puglint:exempt (each step recorded its error on this span)
		return err
	}
	return nil
}

// newPass builds Run's pass over both 30-minute rollups. It reads through the
// writer pool, so the listing's now() comes from the clock completed_at came from.
func newPass(pgW *pgxpool.Pool, ch *sql.DB, cfg config) *pass {
	return &pass{
		read:     dbread.New(pgW),
		write:    dbwrite.New(pgW),
		state:    cron.NewState(pgW, pgW, cron.JobRollups),
		ch:       ch,
		rollups:  []rebuilder{rollup30m.Numeric, rollup30m.Events},
		opts:     rollup30m.Options{MaxMemoryUsage: cfg.MaxMemoryUsage, MaxExecutionTime: cfg.MaxExecutionTime},
		interval: cfg.Interval,
	}
}

// setupFailed logs and records a failure before the pass, and returns it.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("rollups setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "rollups setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}

// poolFailed is setupFailed for a Postgres pool, which recorded its failure on
// the span itself.
func poolFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("rollups setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "rollups setup failed", slogx.Error(err), slog.String("step", step)) // puglint:exempt (the pool recorded it at source)
	return err
}
