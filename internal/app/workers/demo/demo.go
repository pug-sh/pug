// Package demo writes the public demo, a made-up pet shop: first its history, and then
// what happens there as it happens. Both follow a script (internal/app/seed/clickhouse),
// so a worker that starts over goes on where the last one stopped. It writes straight
// into ClickHouse and depends on no other worker (no NATS hop), and the materialized
// views fire on its inserts as they do on real traffic. See docs/architecture/demo.md.
//
// The demo project is found through the demo user (woof@pug.sh), and created on the
// first run, so no project id needs to be configured. The worker is gated by
// PUG_DEMO_ENABLED everywhere (the same flag `pug server` reads to expose the
// demo login): when off, `pug dev` never spawns it and the standalone `pug
// worker demo` idles (stays running, writes nothing, so a k8s Deployment
// doesn't restart-loop).
package demo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sethvargo/go-envconfig"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	clickhousedeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// Enabled reports whether the demo is turned on, via PUG_DEMO_ENABLED. It is the
// single demo switch: it gates the rolling worker everywhere, in `pug dev` (which
// also uses it to decide whether to spawn the goroutine and what to print) and in
// the standalone `pug worker demo` (enforced inside Run), and `pug server`
// reads the same env var to expose AuthService.DemoSignIn. A plain on/off
// switch; the demo project is derived from the demo user, so no project id is
// configured.
//
// A non-empty value that isn't a bool literal is treated as off (fail closed:
// this gates a public, credential-less login) but logged as a misconfiguration,
// so a demo deployment meant to be on isn't silently disabled by a typo. `pug
// server` reaches the same value through envconfig, which rejects a malformed
// bool outright; this is the matching guard on the worker side.
func Enabled(ctx context.Context) bool {
	raw := os.Getenv("PUG_DEMO_ENABLED")
	enabled, malformed := parseEnabled(raw)
	if malformed {
		slog.WarnContext(ctx, "PUG_DEMO_ENABLED is set to a non-boolean value; treating demo as disabled (use true/false)",
			slog.String("value", raw))
	}
	return enabled
}

// parseEnabled interprets the raw PUG_DEMO_ENABLED value: enabled reports whether
// the demo is on; malformed flags a non-empty value that isn't a bool literal (an
// empty value is the legitimate "off" default, not a misconfiguration). Pure so
// the parse boundary is unit-tested.
func parseEnabled(raw string) (enabled, malformed bool) {
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, true
	}
	return v, false
}

func Run(ctx context.Context) error {
	// PUG_DEMO_ENABLED is the single demo switch: off (the default) means no demo
	// anywhere: neither the rolling worker here nor the server's DemoSignIn
	// login. Gating inside Run covers every standalone entry (`pug worker demo`
	// and the cmd/workers/demo binary); `pug dev` additionally checks Enabled()
	// before spawning the goroutine.
	//
	// When disabled, idle instead of returning: this is a long-lived worker, so
	// on k8s an immediate exit (even exit 0) is restarted in a loop under the
	// Deployment's restartPolicy. Block until the process is signalled, then exit
	// cleanly, as the running worker does, so the pod stays Running and does no
	// work until the flag is flipped on. The worker has no health port, so
	// idling trips no probe; it holds no resources (no telemetry/ClickHouse set
	// up below this point).
	if !Enabled(ctx) {
		slog.WarnContext(ctx, "demo worker disabled (PUG_DEMO_ENABLED not true); idling without generating traffic")
		<-ctx.Done()
		return nil
	}

	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Here, since no retry mends a bad one.
	if _, err := pgseed.AdminPasswordFromEnv(); err != nil {
		return err
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return err
	}
	pg, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return err
	}
	defer pg.Close()

	var chCfg clickhousedeps.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return err
	}
	chDB, err := clickhousedeps.NewFromConfig(ctx, &chCfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := chDB.Conn.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close clickhouse connection", slogx.Error(err))
		}
	}()

	keepRunning(ctx, func(ctx context.Context) error { return runOnce(ctx, pg, chDB.Conn) })
	return nil
}

// retryAfter is how long the worker waits before it starts over.
const retryAfter = 30 * time.Second

// keepRunning starts run over whenever it ends, until ctx is done.
func keepRunning(ctx context.Context, run func(context.Context) error) {
	for {
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrBusy) || errors.Is(err, errDeleted) {
			slog.WarnContext(ctx, "the demo worker starts over soon", slogx.Error(err), slog.Duration("after", retryAfter))
		} else {
			slog.ErrorContext(ctx, "the demo worker failed and starts over soon", slogx.Error(err), slog.Duration("after", retryAfter))
			telemetry.RecordError(ctx, err)
		}
		if pause(ctx, retryAfter) != nil {
			return
		}
	}
}

// runOnce finds the demo, or creates it, brings it up to now and plays it until ctx is done or something fails.
func runOnce(ctx context.Context, pg *pgxpool.Pool, ch *clickhousedeps.Conn) error {
	lock, err := TakeLock(ctx, pg)
	if err != nil {
		return err
	}
	defer lock.Close(ctx)

	project, finished, err := pgseed.SeedAccount(ctx, pg)
	if err != nil {
		return fmt.Errorf("seed postgres account: %w", err)
	}
	// Ensure the showcase dashboards on every start (idempotent): they are static
	// config, independent of what the demo holds.
	if err := pgseed.SeedDemoDashboards(ctx, pg, project.ID); err != nil {
		return fmt.Errorf("seed demo dashboards: %w", err)
	}
	d, err := Build(ctx, lock, pg, ch, project, finished, BuildOptions{Months: 6, Rest: true})
	if err != nil {
		return err
	}
	return d.Play(ctx)
}
