// Package ideas runs one pass that tests the ideas of every project on what people did, looks at what the projects try, and then
// looks for more ideas by itself, and returns. Scheduling is the deployment's job (a k8s CronJob).
package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"

	"github.com/pug-sh/pug/internal/app/cron"
	pugconfig "github.com/pug-sh/pug/internal/config"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// passTimeout bounds one pass, which starts nothing in its last 10 minutes. It is over before the next one is due an hour
	// later. The lock is held throughout, so a hang would turn every later run into a green no-op.
	passTimeout = 45 * time.Minute
	// Nobody waits for the answers, so each query leaves most of ClickHouse's cores to those who do, and has longer for it.
	coreShare    = 4 // it runs on one in this many
	queryTimeout = 2 * time.Minute
)

type config struct {
	// Search is whether the pass also looks for ideas by itself, once a week in each project.
	Search pugconfig.DefaultOn `env:"PUG_IDEA_SEARCH_ENABLED,default=true"`
}

// Run makes one pass and returns. The error is the CronJob's exit code; lock contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/ideas").Start(ctx, "ideas.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "config", err)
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
		return fmt.Errorf("ideas pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	// The pass only reads ClickHouse.
	ch, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("ideas pass setup: clickhouse reader pool: %w", err) // The pool recorded it.
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	err = cron.WithLock(ctx, pgW, cron.JobIdeas, func(ctx context.Context) error {
		now := time.Now()
		executor := coreinsights.NewExecutor(ch, coreinsights.WithMaxMemoryUsage(insightsCfg.MaxMemoryUsage))
		cores, err := executor.Cores(ctx)
		if err != nil {
			if coreinsights.OnlyWarned(err) {
				telemetry.RecordError(ctx, err)
			}
			return err
		}
		slowly := executor.ForCron(max(1, cores/coreShare), queryTimeout)
		service := coreideas.NewService(pgW, slowly, coregoals.NewService(pgW, slowly))
		state := cron.NewState(pgW, pgW, cron.JobIdeas)
		// Somebody waits for the tests and the tries, so they come before the searches. When none of them worked, that says nothing
		// about those.
		err = errors.Join(service.ForgetGoals(ctx), carryOut(ctx, state, cron.TaskTestIdeas, now, service.Pass))
		if ctx.Err() == nil {
			err = errors.Join(err, service.TryPass(ctx, now))
		}
		if cfg.Search && ctx.Err() == nil {
			err = errors.Join(err, carryOut(ctx, state, cron.TaskSearchIdeas, now, service.SearchPass))
		}
		return err
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the ideas lock; nothing to do")
			return nil
		}
		slog.ErrorContext(ctx, "ideas pass failed", slogx.Error(err)) // puglint:exempt (recorded where it arose)
		return err
	}
	return nil
}

// carryOut does one of the job's tasks, and notes that it was done when it is known to work.
func carryOut(ctx context.Context, state *cron.State, task cron.Task, now time.Time, pass func(context.Context, time.Time) (works bool, err error)) error {
	works, err := pass(ctx, now)
	if err != nil || !works {
		return err
	}
	return state.MarkRun(ctx, task, now)
}

// setupFailed reports config that would not load. Wrapped so main's stderr
// line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("ideas pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "ideas pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
