// Package weekly runs one pass of the job behind the weekly email: it works out
// how last week went for the projects where that is due, then returns. `pug cron
// alerts` sends the emails. Scheduling is the deployment's job (a k8s CronJob).
package weekly

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"

	"github.com/pug-sh/pug/internal/app/cron"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	corenotes "github.com/pug-sh/pug/internal/core/notes"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	"github.com/pug-sh/pug/internal/core/weeksummary"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// passTimeout bounds one pass. The lock is held throughout, so a hang would turn
// every later run into a green no-op. It ends before the next 15-minute run.
const passTimeout = 10 * time.Minute

// Run makes one pass and returns, and does nothing while the weekly email is off.
// The error is the CronJob's exit code; lock contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/weekly").Start(ctx, "weekly.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var sends corealerts.Kinds
	if err := envconfig.Process(ctx, &sends); err != nil {
		return setupFailed(ctx, "alerts config", err)
	}
	if !sends.WeekSummary {
		slog.InfoContext(ctx, "PUG_WEEKLY_EMAILS_ENABLED is off; nothing to do")
		return nil
	}

	var insightsCfg coreinsights.Config
	if err := envconfig.Process(ctx, &insightsCfg); err != nil {
		return setupFailed(ctx, "insights config", err)
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("weekly pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	// The pass only reads ClickHouse.
	ch, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("weekly pass setup: clickhouse reader pool: %w", err) // The pool recorded it.
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	executor := coreinsights.NewExecutor(ch,
		coreinsights.WithRollup30m(coreinsights.Rollup30mUsable(ctx, ch, insightsCfg)),
		coreinsights.WithMaxMemoryUsage(insightsCfg.MaxMemoryUsage))
	notes := coreannotations.NewService(pgW)
	// No releases service: a week's counts name no new versions.
	job := weeksummary.NewJob(pgW, weeksummary.NewService(executor, corefindings.NewService(executor, notes, nil),
		coregoals.NewService(pgW, executor), coretrackinghealth.NewService(ch, nil), notes),
		corenotes.NewService(ch, pgW, notes, corenotes.Config{}))
	err = cron.WithLock(ctx, pgW, cron.JobWeekly, func(ctx context.Context) error {
		_, err := job.Pass(ctx, time.Now().UTC())
		return err
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the weekly lock; nothing to do")
			return nil
		}
		// A query past one of its limits is only a warning where it fails, so this marks the pass's root span.
		slog.ErrorContext(ctx, "weekly pass failed", slogx.Error(err))
		telemetry.RecordErrorOnSpan(span, err)
		return err
	}
	return nil
}

// setupFailed reports config that would not load. Wrapped so main's stderr
// line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("weekly pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "weekly pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
