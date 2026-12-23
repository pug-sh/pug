package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	alertscron "github.com/pug-sh/pug/internal/app/cron/alerts"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/pug-sh/pug/internal/slogx"
)

func main() {
	ctx, done := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer done()

	dotenv.LoadOrExit(ctx)

	// Run has already logged the failure through the OTLP handler; this line goes
	// to stderr after telemetry shut down, so it says only what main adds.
	if err := alertscron.Run(ctx); err != nil {
		slog.ErrorContext(ctx, "exiting non-zero", slogx.Error(err))
		os.Exit(1)
	}
}
