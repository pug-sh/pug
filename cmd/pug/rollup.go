package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/dotenv"
)

func newRebuildRollupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rebuild-rollup",
		Short: "Fill the 30-minute event rollup from scratch",
		Long: "Creates the 30-minute rollup's materialized view with a cutover 5 minutes\n" +
			"ahead, waits until 2 minutes past it, then inserts every event stamped before\n" +
			"it, one UTC month at a time (docs/architecture/utc-rollup.md). Each event is\n" +
			"counted once, on whichever side of the cutover it was inserted.\n\n" +
			"PUG_ROLLUP_30M_ENABLED must be off on every server while it runs, and is turned on\n" +
			"once it has finished. It refuses a table that already holds rows unless given\n" +
			"--truncate, since it empties the table first; a failed run is redone that way.",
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
			conn, err := chdep.NewWriterPool(ctx, &cfg)
			if err != nil {
				return fmt.Errorf("clickhouse: %w", err)
			}
			defer func() { _ = conn.Close() }()

			truncate, _ := cmd.Flags().GetBool("truncate")
			maxMemory, _ := cmd.Flags().GetUint64("max-memory-usage")
			return coreinsights.RebuildRollup30m(ctx, conn, coreinsights.RebuildOptions{
				Truncate:       truncate,
				MaxMemoryUsage: maxMemory,
				Log:            cmd.OutOrStdout(),
			})
		},
	}
	cmd.Flags().Bool("truncate", false, "empty a table that already holds rows (turn PUG_ROLLUP_30M_ENABLED off first)")
	cmd.Flags().Uint64("max-memory-usage", coreinsights.DefaultRollup30mMaxMemory, "max_memory_usage for each month's INSERT, in bytes")
	return cmd
}
