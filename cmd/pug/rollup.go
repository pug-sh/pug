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
		Long: "Builds the 30-minute event rollup as migration 019 does (docs/architecture/utc-rollup.md):\n" +
			"creates its materialized view with a cutover 30 seconds ahead by ClickHouse's clock,\n" +
			"waits until that clock is 2 minutes past it, inserts every event stamped before it,\n" +
			"one UTC month at a time, and names the view as its last step. Each event is counted\n" +
			"once, on whichever side of the cutover it was inserted. Over an empty events table,\n" +
			"with no insert running, there is nothing to backfill, so it neither sets a cutover\n" +
			"nor waits. It looks for inserts in system.processes: a user that can't read it gets\n" +
			"the cutover and the wait.\n\n" +
			"Migration 019 builds the rollup on upgrade; run this to rebuild it. It refuses a\n" +
			"rollup that holds rows or has a view unless given --truncate, since it empties the\n" +
			"table first: turn PUG_ROLLUP_30M_ENABLED off on every server before passing it.\n" +
			"An interrupted build is redone the same way.\n\n" +
			"--rollup numeric rebuilds the numeric property rollup instead, which migration 022\n" +
			"builds (docs/architecture/numeric-rollup.md), by swapping a copy in: it builds a copy\n" +
			"beside the table on a cutover as above, gives the live view the code's query, deletes\n" +
			"from the copy what purge and retention deleted from the table meanwhile, and\n" +
			"exchanges the copy in, so servers read a complete table throughout and\n" +
			"PUG_ROLLUP_30M_ENABLED stays on. It then deletes from the table what they deleted\n" +
			"from the old one before the exchange. Each wait on a table's deletes lasts at most\n" +
			"10 minutes. It refuses, changing nothing, a database whose engine isn't Atomic, a\n" +
			"rollup with no finished build, a user without the ALTER VIEW MODIFY QUERY grant on\n" +
			"its view, a disk with less free space than twice the table, a table whose columns\n" +
			"aren't the code's, and a table with a failing mutation; --truncate rebuilds it in\n" +
			"place instead, as above. A rebuild stopped part way drops its copy and the copy's\n" +
			"view on its way out, and is started over by a rerun. One that stops after the\n" +
			"exchange says so: readers see the copy.\n\n" +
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
			db, err := chdep.OpenDB(&cfg)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = db.Close() }()

			if swap {
				return r.Rebuild(ctx, db, rollup30m.Options{MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
			}
			return r.Build(ctx, db, rollup30m.Options{Truncate: truncate, MaxMemoryUsage: maxMemory, MaxExecutionTime: maxTime})
		},
	}
	cmd.Flags().String("rollup", "events", "which rollup to rebuild: events or numeric")
	cmd.Flags().Bool("truncate", false, "replace a rollup that holds rows or has a view (turn PUG_ROLLUP_30M_ENABLED off first)")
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
// swapping a copy in, as the numeric rollup is unless truncate asks for a
// rebuild in place.
func rebuildTarget(name string, truncate bool) (r *rollup30m.Rollup, swap bool, err error) {
	switch name {
	case "events":
		return rollup30m.Events, false, nil
	case "numeric":
		return rollup30m.Numeric, !truncate, nil
	}
	return nil, false, fmt.Errorf("--rollup %q: want events or numeric", name)
}
