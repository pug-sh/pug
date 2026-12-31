// Package repairrollups runs one pass that corrects the event rollups where they count otherwise than events does, then returns
// (docs/architecture/clickhouse.md, "Repairs"). Scheduling is the deployment's job (a k8s CronJob).
package repairrollups

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/insights/rolluprepair"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// passTimeout bounds one pass. The lock is held throughout, so a hang would turn
	// every later run into a green no-op. It ends before the next hourly run.
	passTimeout = 45 * time.Minute
	// overlap is how far before the last pass's time a pass looks for new events. Those of its last two minutes were too new for it,
	// and an insert can take a while to show.
	overlap = 10 * time.Minute
)

// The rollups are repaired one after the other, and one can fail or be skipped alone, so each has its own time.
const (
	taskHalfHours cron.Task = "half_hours"
	taskDays      cron.Task = "days"
)

// Config is the job's switch. Off, it does nothing.
type Config struct {
	Enabled bool `env:"PUG_ROLLUP_REPAIR_ENABLED,default=false"`
}

// Run repairs both rollups once and returns. The error is the CronJob's exit code; lock contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/repair_rollups").Start(ctx, "repair_rollups.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "rollup repair config", err)
	}
	if !cfg.Enabled {
		slog.InfoContext(ctx, "PUG_ROLLUP_REPAIR_ENABLED is off, so this pass corrects nothing")
		return nil
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("rollup repair pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return setupFailed(ctx, "clickhouse config", err)
	}
	ch, err := chdb.NewWriterPool(ctx, &chCfg)
	if err != nil {
		return fmt.Errorf("rollup repair pass setup: clickhouse writer pool: %w", err) // The pool recorded it.
	}
	defer func() {
		if err := ch.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	p := pass{repairer: rolluprepair.New(ch), state: cron.NewState(pgW, pgW, cron.JobRepairRollups)}
	err = cron.WithLock(ctx, pgW, cron.JobRepairRollups, func(ctx context.Context) error {
		return errors.Join(p.repair(ctx, rolluprepair.HalfHours, taskHalfHours), p.repair(ctx, rolluprepair.Days, taskDays))
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another repair holds the rollup repair lock; nothing to do")
			return nil
		}
		slog.ErrorContext(ctx, "rollup repair pass failed", slogx.Error(err)) // puglint:exempt (each step recorded its error on this span)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

type pass struct {
	repairer *rolluprepair.Repairer
	state    *cron.State
}

// repair corrects a rollup where it got events since its last repair. It notes its own time only at the end, so the next pass makes
// up for one that failed, was cut off or was skipped.
func (p pass) repair(ctx context.Context, rollup rolluprepair.Rollup, task cron.Task) error {
	skipped := func(why string) error {
		slog.WarnContext(ctx, "a rollup wasn't repaired; the next pass makes up for it", slog.String("table", rollup.Table), slog.String("reason", why))
		return nil
	}
	before, err := p.repairer.State(ctx, rollup)
	if err != nil {
		return err
	}
	if before.Busy != "" {
		return skipped(before.Busy)
	}
	now, err := p.repairer.Now(ctx)
	if err != nil {
		return err
	}
	last, err := p.state.LastRun(ctx, task)
	if err != nil {
		return err
	}
	scope := rolluprepair.Scope{From: firstDay(now)}
	if !last.IsZero() {
		scope.Since = last.Add(-overlap)
	}
	groups, err := p.repairer.Find(ctx, rollup, scope)
	if err != nil {
		return err
	}
	if err := p.log(ctx, rollup, groups); err != nil {
		return err
	}
	if err := p.repairer.Correct(ctx, rollup, groups); errors.Is(err, rolluprepair.ErrRunning) {
		return skipped(err.Error())
	} else if err != nil {
		return err
	}
	after, err := p.repairer.State(ctx, rollup)
	if err != nil {
		return err
	}
	if after != before {
		return skipped("a rebuild or a delete began meanwhile")
	}
	return p.state.MarkRun(ctx, task, now)
}

// log says how much is off, and names each project's month that loses more than half of its events: a batch that arrived over and
// over, or events that somebody deleted.
func (p pass) log(ctx context.Context, rollup rolluprepair.Rollup, groups []rolluprepair.Group) error {
	var stored, counted int64
	for _, g := range groups {
		stored += g.Stored
		counted += g.Counted
	}
	slog.InfoContext(ctx, "correcting a rollup", slog.String("table", rollup.Table), slog.Int("off", len(groups)),
		slog.Int64("stored", stored), slog.Int64("counted", counted))
	losses, err := p.repairer.Losses(ctx, rollup, groups)
	if err != nil {
		return err
	}
	for _, l := range losses {
		slog.WarnContext(ctx, "a project's month loses more than half of its events", slog.String("table", rollup.Table),
			slog.String("project_id", l.ProjectID), slog.String("month", l.Month.Format("2006-01")), slog.Int64("counted", l.Counted), slog.Int64("too_many", l.TooMany))
	}
	return nil
}

// firstDay is the first day that a pass looks at: 30 days ago, but after the first of the previous month. Retention may have cut up
// to there, and in a time zone ahead of UTC that day of the daily rollup begins before it.
func firstDay(now time.Time) time.Time {
	now = now.UTC()
	first := time.Date(now.Year(), now.Month(), now.Day()-30, 0, 0, 0, 0, time.UTC)
	if kept := time.Date(now.Year(), now.Month()-1, 2, 0, 0, 0, 0, time.UTC); first.Before(kept) {
		return kept
	}
	return first
}

// setupFailed reports config that would not load. Wrapped so main's stderr
// line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("rollup repair pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "rollup repair pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
