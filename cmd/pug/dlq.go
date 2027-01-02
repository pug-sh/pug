package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/spf13/cobra"
)

// withDLQ runs what `pug events` and `pug profiles` do with a DLQ.
func withDLQ[C interface{ Close() }](cmd *cobra.Command, open func(context.Context) (C, error), fn func(context.Context, C) error) error {
	ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer done()

	// Only errors, since a warning about each try for a held lock says nothing the output doesn't.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	dotenv.LoadOrExit(ctx)

	cli, err := open(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()
	return fn(ctx, cli)
}

func messageNumbers(args []string, what string) ([]uint64, error) {
	numbers := make([]uint64, len(args))
	for i, arg := range args {
		n, err := strconv.ParseUint(arg, 10, 64)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("%q is not %s", arg, what)
		}
		numbers[i] = n
	}
	return numbers, nil
}
