package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/dotenv"
)

func newRebuildRollupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rebuild-rollup",
		Short: "Rebuild a 30-minute rollup from scratch",
		Long: "Rebuilds a 30-minute rollup by swapping a copy in: the event rollup, or with\n" +
			"--rollup numeric the numeric property rollup (docs/architecture/utc-rollup.md and\n" +
			"numeric-rollup.md). It builds a copy beside the table as migrations 019 and 022\n" +
			"build the rollup: creates the copy's materialized view with a cutover 30 seconds\n" +
			"ahead by ClickHouse's clock, waits until that clock is 2 minutes past it, and\n" +
			"inserts every event stamped before it, one UTC month at a time, so each event is\n" +
			"counted once, on whichever side of the cutover it was inserted. It then gives the\n" +
			"live view the code's query and exchanges the copy in, so servers read a complete\n" +
			"table throughout and PUG_ROLLUP_30M_ENABLED stays on. It refuses, changing nothing,\n" +
			"a database whose engine isn't Atomic, a rollup with no finished build, a user\n" +
			"without the ALTER VIEW MODIFY QUERY grant on its view, a disk with less free space\n" +
			"than twice the table, and a table whose columns aren't the code's. A rebuild\n" +
			"stopped part way drops its copy and the copy's view on its way out, and is started\n" +
			"over by a rerun.\n\n" +
			"--truncate rebuilds in place instead, as the migrations build: it empties the table\n" +
			"first, so turn PUG_ROLLUP_30M_ENABLED off on every server before passing it, and\n" +
			"back on once it has finished. Over an empty events table, with no insert running,\n" +
			"there is nothing to backfill, so it neither sets a cutover nor waits. It looks for\n" +
			"inserts in system.processes: a user that can't read it gets the cutover and the\n" +
			"wait. An interrupted build is redone the same way.\n\n" +
			"Every build takes its rollup's lock, the table <rollup table>_build_lock, and\n" +
			"refuses while another run holds it, as do the down steps of migrations 019 and 022,\n" +
			"which drop a rollup. Still, start none while `pug migrate` runs. A run drops its\n" +
			"lock when it ends, stopped by a signal included, unless ClickHouse stays out of its\n" +
			"reach for 30 seconds, when its error says how to drop it. A restart of ClickHouse\n" +
			"empties the lock, and the next run takes an empty lock over. A run killed outright\n" +
			"leaves its lock, and the next run's refusal says how to drop it. A run takes the\n" +
			"lock by renaming a table of its own, <lock>_<run id>, into place; one killed between\n" +
			"the two leaves that table, which blocks nothing and can be dropped. Every run needs\n" +
			"CLICKHOUSE_URL to reach ClickHouse's native port (clickhouse://), and refuses HTTP,\n" +
			"where a restart of ClickHouse doesn't stop a run that outlived its lock.\n\n" +
			"Each month's INSERT runs under --max-execution-time. Where the ClickHouse user's\n" +
			"profile caps max_execution_time, the default hour fits under the cap, and a longer\n" +
			"time given is refused. Where the profile doesn't let the user change it, a time given\n" +
			"is refused, and a month runs until the connection's read timeout, 300 seconds unless\n" +
			"CLICKHOUSE_URL sets read_timeout (as ?read_timeout=2h). A profile that fixes\n" +
			"timeout_overflow_mode to break is refused, since a month stopped at its limit would\n" +
			"insert part of its rows.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name, _ := cmd.Flags().GetString("rollup")
			truncate, _ := cmd.Flags().GetBool("truncate")
			maxMemory, _ := cmd.Flags().GetUint64("max-memory-usage")
			maxTime := maxExecutionTime(cmd)
			r, swap, err := rebuildTarget(name, truncate)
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
			// A database/sql handle, as goose gives the migrations that run the same build.
			db, err := chdep.OpenDB(&cfg)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = db.Close() }()

			if swap {
				return r.Rebuild(ctx, db, rollup30m.Options{MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
			}
			return r.Build(ctx, db, rollup30m.Options{MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
		},
	}
	cmd.Flags().String("rollup", "events", "which rollup to rebuild: events or numeric")
	cmd.Flags().Bool("truncate", false, "rebuild in place, emptying the table first (turn PUG_ROLLUP_30M_ENABLED off on every server first)")
	cmd.Flags().Uint64("max-memory-usage", rollup30m.DefaultMaxMemory, "max_memory_usage for each month's INSERT, in bytes")
	cmd.Flags().Duration("max-execution-time", rollup30m.DefaultMaxExecutionTime, "time limit for each month's INSERT, such as 90m; 0 means the default hour, not unlimited")
	return cmd
}

// maxExecutionTime returns --max-execution-time, or 0 where it wasn't given:
// the default, which a cap on max_execution_time in the ClickHouse user's
// profile can lower, where a time given over the cap is refused.
func maxExecutionTime(cmd *cobra.Command) time.Duration {
	if !cmd.Flags().Changed("max-execution-time") {
		return 0
	}
	d, _ := cmd.Flags().GetDuration("max-execution-time")
	return d
}

// rebuildTarget returns the rollup --rollup names, and whether to rebuild it by
// swapping a copy in, as either rollup is unless truncate asks for a rebuild in
// place.
func rebuildTarget(name string, truncate bool) (r *rollup30m.Rollup, swap bool, err error) {
	switch name {
	case "events":
		return rollup30m.Events, !truncate, nil
	case "numeric":
		return rollup30m.Numeric, !truncate, nil
	}
	return nil, false, fmt.Errorf("--rollup %q: want events or numeric", name)
}
