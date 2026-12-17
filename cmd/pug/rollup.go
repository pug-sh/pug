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
			"live view the code's query, deletes from the copy what purge and retention deleted\n" +
			"from the table meanwhile, and exchanges the copy in, so servers read a complete\n" +
			"table throughout and PUG_ROLLUP_30M_ENABLED stays on. Last, it deletes from the\n" +
			"table what they deleted from the old one before the exchange. Each wait on a\n" +
			"table's deletes lasts at most 10 minutes. It refuses, changing nothing, a database\n" +
			"whose engine isn't Atomic, a rollup with no finished build, a user without the\n" +
			"ALTER VIEW MODIFY QUERY grant on its view, a disk with less free space than twice\n" +
			"the table, a table whose columns aren't the code's, and a table with a failing\n" +
			"mutation. A rebuild stopped part way drops its copy and the copy's view on its way\n" +
			"out, and is started over by a rerun. One that stops after the exchange says so:\n" +
			"readers see the copy.\n\n" +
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
			"time given is refused. Where it sets a minimum, a default under it rises to it, and\n" +
			"a shorter time given is refused. Where the profile doesn't let the user change it, a\n" +
			"time given is refused, and a month runs under the profile's value less about 4\n" +
			"seconds, which clickhouse-go then sends, where that value is a whole number of\n" +
			"seconds, 7 or more. Otherwise it runs under the profile's limit and until the\n" +
			"connection's read timeout, 300 seconds unless CLICKHOUSE_URL sets read_timeout (as\n" +
			"?read_timeout=2h). A profile that refuses the value a month sends, its time plus 4\n" +
			"seconds, refuses the run before anything changes. Every read a run acts on sets each\n" +
			"overflow mode to throw, so a read past one of the profile's limits fails rather than\n" +
			"returning part of its answer. The months' INSERTs, and a rebuild's reads of events'\n" +
			"floors, read events with the deletes still running on them applied, which the other\n" +
			"reads don't, and none uses the query condition cache. A month's GROUP BY spills to\n" +
			"disk at half --max-memory-usage, and its INSERT turns optimize_on_insert off, and a\n" +
			"rebuild queues its deletes with mutations_sync = 0. Each statement that drops or\n" +
			"empties one of the rollup's tables sets max_table_size_to_drop = 0, past\n" +
			"ClickHouse's limit on the size of a table it drops, 50 GB unless the server sets it:\n" +
			"a run drops or empties only the rollup's own tables, a rebuild's copy and the table\n" +
			"it swapped out, and the table a build starts over. A profile whose limits refuse a\n" +
			"value a run sends, as a value the user can't change, a minimum, a maximum or a value\n" +
			"it refuses, is refused before anything changes, naming each such value, and for\n" +
			"max_memory_usage and the spill, a --max-memory-usage that meets the limits on both,\n" +
			"where one does. A value the profile already sets is taken whatever its limits.",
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
			// It skips createConnection's version check, so the rebuild runs it here: a
			// server without bucketed Map can't attach events, and the check names the
			// version where the rebuild would only find no table. One that has it, below the
			// floor, returns a map's keys in another order, which no rollup's rows depend on.
			db, err := chdep.OpenDB(&cfg)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = db.Close() }()
			var version string
			if err := db.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
				return fmt.Errorf("read the ClickHouse version: %w", err)
			}
			if err := chdep.CheckVersion(ctx, version); err != nil {
				return err
			}

			if swap {
				return r.Rebuild(ctx, db, rollup30m.Options{MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
			}
			return r.Build(ctx, db, rollup30m.Options{MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
		},
	}
	cmd.Flags().String("rollup", "events", "which rollup to rebuild: events or numeric")
	cmd.Flags().Bool("truncate", false, "rebuild in place, emptying the table first (turn PUG_ROLLUP_30M_ENABLED off on every server first)")
	cmd.Flags().Uint64("max-memory-usage", rollup30m.DefaultMaxMemory, "max_memory_usage for each month's INSERT, in bytes; its GROUP BY spills to disk at half")
	cmd.Flags().Duration("max-execution-time", rollup30m.DefaultMaxExecutionTime, "time limit for each month's INSERT, such as 90m; 0 means the default hour, not unlimited")
	return cmd
}

// maxExecutionTime returns --max-execution-time, or 0 where it wasn't given:
// the default, which a cap on max_execution_time in the ClickHouse user's
// profile can lower, a minimum raise and a fixed value replace, where a time
// given over the cap, under the minimum or at all under a fixed value is
// refused.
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
