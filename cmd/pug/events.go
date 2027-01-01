package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	appevents "github.com/pug-sh/pug/internal/app/events"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/spf13/cobra"
)

var eventsToolCmd = newEventsCmd()

func newEventsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Find and restore events that never reached ClickHouse, as an operator",
	}
	failed := &cobra.Command{
		Use:   "failed [<batch>]",
		Short: "List the batches that the events worker gave up on, or describe one batch",
		Long: "The events worker gives up on a batch after five tries, or at once if it can never\n" +
			"be stored. NATS then keeps it in the DLQ for 30 days. This lists those batches and\n" +
			"why each failed. With a batch's number, it prints when that batch was accepted, why\n" +
			"it failed, and the id, name and time of each event in it.\n\n" +
			"It reads only NATS, so it works while ClickHouse is down.",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			numbers, err := batchNumbers(args)
			if err != nil {
				return err
			}
			return withEventsCLI(cmd, func(ctx context.Context, cli *appevents.CLI) error {
				if len(numbers) == 1 {
					return cli.FailedBatch(ctx, cmd.OutOrStdout(), numbers[0])
				}
				return cli.Failed(ctx, cmd.OutOrStdout())
			})
		},
	}
	restore := &cobra.Command{
		Use:   "restore [<batch>...] [--since <time> [--until <time>]] [--dry-run]",
		Short: "Send the events that ClickHouse doesn't have back to the events worker",
		Long: "Looks each event up in ClickHouse, sends the missing ones back to the events worker,\n" +
			"waits for it, and removes a batch from the DLQ once none of its events is missing.\n" +
			"An event that ClickHouse has is never sent, since charts would count it twice. Events\n" +
			"of deleted projects and of erased people are left out.\n\n" +
			"It looks at every batch in the DLQ. With numbers it looks at those batches instead,\n" +
			"and with --since at every batch accepted since then, whether they are in the DLQ or\n" +
			"not. NATS keeps each for 30 days.\n\n" +
			"Fix the cause first: when none of the first 10 batches can be stored, it sends no\n" +
			"more. It can be stopped at any moment and run again. A pass of `pug cron erasure`\n" +
			"that starts meanwhile does nothing. It needs the server's DATABASE_URL and the\n" +
			"worker's NATS_URL and CLICKHOUSE_URL.",
		Example: "  pug events restore --dry-run\n" +
			"  pug events restore\n" +
			"  pug events restore 48211 48212\n" +
			"  pug events restore --since 2026-12-30T10:00:00Z --until 2026-12-30T12:00:00Z\n" +
			"  pug events restore --since 2h",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := restoreOptions(cmd, args, time.Now())
			if err != nil {
				return err
			}
			return withEventsCLI(cmd, func(ctx context.Context, cli *appevents.CLI) error {
				return cli.Restore(ctx, cmd.OutOrStdout(), opts)
			})
		},
	}
	restore.Flags().String("since", "", "look at every batch accepted since this time, or since this long ago")
	restore.Flags().String("until", "", "with --since, look at none accepted after this time")
	restore.Flags().Bool("dry-run", false, "print what a restore would do, and change nothing")
	cmd.AddCommand(failed, restore)
	return cmd
}

func restoreOptions(cmd *cobra.Command, args []string, now time.Time) (appevents.RestoreOptions, error) {
	var opts appevents.RestoreOptions
	var err error
	if opts.Batches, err = batchNumbers(args); err != nil {
		return opts, err
	}
	opts.DryRun, _ = cmd.Flags().GetBool("dry-run")
	since, until := cmd.Flags().Lookup("since"), cmd.Flags().Lookup("until")
	if until.Changed && !since.Changed {
		return opts, errors.New("--until needs --since")
	}
	if !since.Changed {
		return opts, nil
	}
	if len(args) > 0 {
		return opts, errors.New("pass batch numbers or --since, not both")
	}
	if opts.Since, err = moment(since.Value.String(), now); err != nil {
		return opts, fmt.Errorf("--since: %w", err)
	}
	if until.Changed {
		if opts.Until, err = moment(until.Value.String(), now); err != nil {
			return opts, fmt.Errorf("--until: %w", err)
		}
		if !opts.Until.After(opts.Since) {
			return opts, errors.New("--until must be later than --since")
		}
	}
	return opts, nil
}

func batchNumbers(args []string) ([]uint64, error) {
	numbers := make([]uint64, len(args))
	for i, arg := range args {
		n, err := strconv.ParseUint(arg, 10, 64)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("%q is not a batch number, such as `pug events failed` prints", arg)
		}
		numbers[i] = n
	}
	return numbers, nil
}

// moment reads a time, or how long ago it was.
func moment(s string, now time.Time) (time.Time, error) {
	if ago, err := time.ParseDuration(s); err == nil && ago >= 0 {
		return now.Add(-ago), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is neither a time, such as 2026-12-30T10:00:00Z, nor how long ago, such as 2h", s)
	}
	return t, nil
}

func withEventsCLI(cmd *cobra.Command, fn func(context.Context, *appevents.CLI) error) error {
	ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer done()

	// Only errors, since a warning about each try for a held lock says nothing the output doesn't.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	dotenv.LoadOrExit(ctx)

	cli, err := appevents.New(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()
	return fn(ctx, cli)
}
