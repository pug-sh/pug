package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"

	"github.com/pug-sh/pug/internal/app/rolluprepair"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/dotenv"
)

func newRebuildRollupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rebuild-rollup",
		Short: "Rebuild the 30-minute event rollup from scratch",
		Long: "Builds the 30-minute rollup as migration 019 does (docs/architecture/utc-rollup.md):\n" +
			"creates its materialized view with a cutover 30 seconds ahead by ClickHouse's clock,\n" +
			"waits until that clock is 2 minutes past it, inserts every event stamped before it,\n" +
			"one UTC month at a time, and names the view as its last step. Each event is counted\n" +
			"once, on whichever side of the cutover it was inserted, and so is one that was sent\n" +
			"twice before the build. Over an empty events table, with no insert running, there is\n" +
			"nothing to backfill, so it neither sets a cutover nor waits. It looks for inserts in\n" +
			"system.processes: a user that can't read it gets the cutover and the wait.\n\n" +
			"Migration 019 builds the rollup on upgrade; run this to rebuild it. It refuses a\n" +
			"rollup that holds rows or has a view unless given --truncate, since it empties the\n" +
			"table first: turn PUG_ROLLUP_30M_ENABLED off on every server and on `pug scheduler`,\n" +
			"or `pug cron tiles` and `pug cron weekly`, and make sure no other build or\n" +
			"`pug migrate` is running, before passing it. An interrupted build is redone the\n" +
			"same way.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer done()

			slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
			dotenv.LoadOrExit(ctx)

			var cfg chdep.Config
			if err := envconfig.Process(ctx, &cfg); err != nil {
				return fmt.Errorf("clickhouse config: %w", err)
			}
			// A database/sql handle, as goose gives migration 019, which runs the same build.
			db, err := sql.Open("clickhouse", cfg.URL)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = db.Close() }()

			truncate, _ := cmd.Flags().GetBool("truncate")
			maxMemory, _ := cmd.Flags().GetUint64("max-memory-usage")
			return rollup30m.Build(ctx, db, rollup30m.Options{Truncate: truncate, MaxMemoryUsage: maxMemory})
		},
	}
	cmd.Flags().Bool("truncate", false, "replace a rollup that holds rows or has a view (turn PUG_ROLLUP_30M_ENABLED off first)")
	cmd.Flags().Uint64("max-memory-usage", rollup30m.DefaultMaxMemory, "max_memory_usage for each month's INSERT, in bytes")
	return cmd
}

func newRepairRollupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repair-rollups",
		Short: "List where the event rollups count wrong, and correct them",
		Long: "Compares both event rollups with events and lists where they count something else,\n" +
			"by project, event and day (docs/architecture/clickhouse.md). Mostly that is an event\n" +
			"that reached pug twice: events keeps one copy, and the rollups have counted both.\n" +
			"With --apply it corrects them, while servers go on reading them.\n\n" +
			"STORED is what events holds and COUNTED what the rollup counts, for the 30-minute\n" +
			"rollup in the half hours that are off. Where both are the same, the counts of some\n" +
			"country, page or other property are off. A day is UTC's for the 30-minute rollup, and\n" +
			"that of ClickHouse's time zone for the daily one.\n\n" +
			"It can't tell a copy from an event that somebody deleted from events, so look at the\n" +
			"list first. Without --project it leaves out a project's month that would lose more\n" +
			"than half of its events. An event under two minutes old may not have reached the\n" +
			"rollups yet, so what it counts in waits for a later run. A rollup is left alone while\n" +
			"it is rebuilt, or while ClickHouse deletes from it or from events.\n\n" +
			"It runs one query at a time, on a quarter of ClickHouse's cores and with at most\n" +
			"4 GiB of memory. Run it again after it was cut off: it takes up what is left.\n\n" +
			"With PUG_ROLLUP_REPAIR_ENABLED on, `pug cron repair-rollups` does this every hour for\n" +
			"what got events since its last run, at most 30 days back, and never for the first of\n" +
			"the previous month or before it. Only one of the two corrects at a time, by a lock in\n" +
			"Postgres, which --apply needs for that.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := repairOptions(cmd)
			if err != nil {
				return err
			}
			ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer done()

			slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
			dotenv.LoadOrExit(ctx)

			var cfg chdep.Config
			if err := envconfig.Process(ctx, &cfg); err != nil {
				return fmt.Errorf("clickhouse config: %w", err)
			}
			ch, err := chdep.NewWriterPool(ctx, &cfg)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = ch.Close() }()
			var pgW *pgxpool.Pool
			if opts.Apply {
				var cfg postgres.Config
				if err := envconfig.Process(ctx, &cfg); err != nil {
					return fmt.Errorf("postgres config: %w", err)
				}
				if pgW, err = postgres.NewWriterPool(ctx, &cfg); err != nil {
					return fmt.Errorf("postgres: %w", err)
				}
				defer pgW.Close()
			}
			return rolluprepair.Repair(ctx, ch, pgW, cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().String("project", "", "only this project, by its id")
	cmd.Flags().String("event", "", "only this event, such as page_view")
	cmd.Flags().String("from", "", "the first day, as YYYY-MM-DD")
	cmd.Flags().String("to", "", "the last day, as YYYY-MM-DD")
	cmd.Flags().Bool("apply", false, "correct what is off; without it nothing is changed")
	return cmd
}

// repairOptions reads the flags of repair-rollups. One that is given without a value, as by a script
// whose variable is empty, must not mean everything.
func repairOptions(cmd *cobra.Command) (rolluprepair.Options, error) {
	var opts rolluprepair.Options
	opts.Apply, _ = cmd.Flags().GetBool("apply")
	for _, f := range []struct {
		name string
		to   *string
	}{{"project", &opts.ProjectID}, {"event", &opts.Kind}} {
		v := flagIfSet(cmd, f.name, cmd.Flags().GetString)
		if v == nil {
			continue
		}
		if *v == "" {
			return rolluprepair.Options{}, fmt.Errorf("--%s must not be empty", f.name)
		}
		*f.to = *v
	}
	for _, f := range []struct {
		name string
		to   *time.Time
	}{{"from", &opts.From}, {"to", &opts.To}} {
		v := flagIfSet(cmd, f.name, cmd.Flags().GetString)
		if v == nil {
			continue
		}
		day, err := time.Parse(time.DateOnly, *v)
		// ClickHouse's dates begin in 1970, and it takes the year 0 for this one. Go's zero time would mean no limit.
		if err != nil || day.Year() < 1970 {
			return rolluprepair.Options{}, fmt.Errorf("--%s must be a YYYY-MM-DD date, got %q", f.name, *v)
		}
		*f.to = day
	}
	if !opts.To.IsZero() && opts.From.After(opts.To) {
		return rolluprepair.Options{}, errors.New("--from is after --to")
	}
	return opts, nil
}
