// Package selfanalytics runs one pass that tells one of pug's own projects about pug's customers, then returns
// (docs/architecture/self-analytics.md). Scheduling is the deployment's job (a k8s CronJob).
package selfanalytics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"

	"github.com/pug-sh/pug/internal/app/cron"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreselfanalytics "github.com/pug-sh/pug/internal/core/selfanalytics"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// passTimeout bounds one pass, so that it is over before the next one is due. That one goes on where this one stopped.
	passTimeout = 3 * time.Minute
	// Nobody waits for the answers, so each query leaves most of ClickHouse's cores to those who do.
	coreShare    = 4 // it runs on one in this many
	queryTimeout = time.Minute
)

// Run makes one pass and returns. The error is the CronJob's exit code; lock contention is not a failure, and neither is a
// deployment that names no project.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/self_analytics").Start(ctx, "self_analytics.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg coreselfanalytics.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "self analytics config", err)
	}
	if cfg.ProjectID == "" {
		slog.InfoContext(ctx, "PUG_SELF_ANALYTICS_PROJECT_ID isn't set, so this pass does nothing")
		return nil
	}
	var insightsCfg coreinsights.Config
	if err := envconfig.Process(ctx, &insightsCfg); err != nil {
		return setupFailed(ctx, "insights config", err)
	}

	// The server's switch, so that the two agree on how many events are free.
	var billingCfg corebilling.Config
	if err := envconfig.Process(ctx, &billingCfg); err != nil {
		return setupFailed(ctx, "billing config", err)
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("self analytics pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()
	ents, err := entitlement.NewService(pgW, pgW, billingCfg)
	if err != nil {
		return setupFailed(ctx, "entitlements", err)
	}

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	// The pass only reads ClickHouse. Its events go through the queue, as an SDK's do.
	ch, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("self analytics pass setup: clickhouse reader pool: %w", err) // The pool recorded it.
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

	err = cron.WithLock(ctx, pgW, cron.JobSelfAnalytics, func(ctx context.Context) error {
		executor := coreinsights.NewExecutor(ch, coreinsights.WithMaxMemoryUsage(insightsCfg.MaxMemoryUsage))
		cores, err := executor.Cores(ctx)
		if err != nil {
			return err
		}
		return coreselfanalytics.NewService(cfg, pgW, ents, executor.ForCron(max(1, cores/coreShare), queryTimeout), nc.GetJetStream()).Pass(ctx)
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the self analytics lock; nothing to do")
			return nil
		}
		if _, limited := errors.AsType[*coreinsights.LimitError](err); limited {
			telemetry.RecordError(ctx, err) // It was only a warning where it arose.
		}
		slog.ErrorContext(ctx, "self analytics pass failed", slogx.Error(err)) // puglint:exempt (recorded where it arose)
		return err
	}
	return nil
}

// setupFailed reports config that would not load. Wrapped so main's stderr
// line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("self analytics pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "self analytics pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
