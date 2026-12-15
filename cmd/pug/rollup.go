package main

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	_ "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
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
			"once, on whichever side of the cutover it was inserted. Over an empty events table,\n" +
			"with no insert running, there is nothing to backfill, so it neither sets a cutover\n" +
			"nor waits. It looks for inserts in system.processes: a user that can't read it gets\n" +
			"the cutover and the wait.\n\n" +
			"Migration 019 builds the rollup on upgrade; run this to rebuild it. It refuses a\n" +
			"rollup that holds rows or has a view unless given --truncate, since it empties the\n" +
			"table first: turn PUG_ROLLUP_30M_ENABLED off on every server, and make sure no other\n" +
			"build or `pug migrate` is running, before passing it. An interrupted build is\n" +
			"redone the same way.",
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
			// It skips createConnection's version check, so the rebuild runs it here: a
			// rebuild reads single keys, which a server below the floor still returns
			// right, but on one without bucketed Map events can't attach, and the check
			// names the version where the rebuild would only find no table.
			db, err := sql.Open("clickhouse", cfg.URL)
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

			truncate, _ := cmd.Flags().GetBool("truncate")
			maxMemory, _ := cmd.Flags().GetUint64("max-memory-usage")
			return rollup30m.Build(ctx, db, rollup30m.Options{Truncate: truncate, MaxMemoryUsage: maxMemory})
		},
	}
	cmd.Flags().Bool("truncate", false, "replace a rollup that holds rows or has a view (turn PUG_ROLLUP_30M_ENABLED off first)")
	cmd.Flags().Uint64("max-memory-usage", rollup30m.DefaultMaxMemory, "max_memory_usage for each month's INSERT, in bytes")
	return cmd
}
