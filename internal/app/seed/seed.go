// Package seed orchestrates the `pug seed` command: it resets the data stores and
// builds the demo as the demo worker does (internal/app/workers/demo), without
// going on to play it. The CLI layer (cmd/pug) only parses flags and calls Run,
// keeping the orchestration testable and out of main.
package seed

import (
	"context"
	"fmt"
	"log/slog"

	migrateclickhouse "github.com/pug-sh/pug/internal/app/migrate/clickhouse"
	migratepostgres "github.com/pug-sh/pug/internal/app/migrate/postgres"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/app/workers/demo"
	chdeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	pgdeps "github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
)

// Options configures a seed run. The CLI populates these from its flags.
type Options struct {
	Months  int  // of history in a new demo, 1 to 6
	NoReset bool // keep the stores as they are, and only bring the demo up to now
}

// Run resets the stores (unless NoReset) and builds the demo. The reset rolls
// both stores' migrations down then up, so they start from a clean schema.
// NoReset deletes nothing: an unfinished demo is finished, a finished one goes on
// where it stopped, and beside an old one the new one is built.
func Run(ctx context.Context, opts Options) error {
	// Whatever is wrong fails here, before the reset drops anything.
	if opts.Months < 1 || opts.Months > 6 {
		return fmt.Errorf("the demo's history can be 1 to 6 months long, not %d", opts.Months)
	}
	if _, err := pgseed.AdminPasswordFromEnv(); err != nil {
		return err
	}
	var pgCfg pgdeps.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return err
	}
	pg, err := pgdeps.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return err
	}
	defer pg.Close()
	lock, err := demo.TakeLock(ctx, pg)
	if err != nil {
		return err
	}
	defer lock.Close(ctx)

	if !opts.NoReset {
		if err := resetStores(ctx); err != nil {
			return err
		}
	}

	var chCfg chdeps.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return err
	}
	chDB, err := chdeps.NewFromConfig(ctx, &chCfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := chDB.Conn.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	project, finished, err := pgseed.SeedAccount(ctx, pg)
	if err != nil {
		return fmt.Errorf("seed account: %w", err)
	}
	if err := pgseed.SeedDemoDashboards(ctx, pg, project.ID); err != nil {
		return fmt.Errorf("seed demo dashboards: %w", err)
	}
	if _, err := demo.Build(ctx, lock, pg, chDB.Conn, project, finished, demo.BuildOptions{Months: opts.Months}); err != nil {
		return fmt.Errorf("build the demo: %w", err)
	}
	slog.InfoContext(ctx, "demo seed complete", slog.String("project_id", project.ID))
	return nil
}

// resetStores rolls Postgres and ClickHouse migrations all the way down then
// back up, so the seed starts from a clean schema.
func resetStores(ctx context.Context) error {
	for _, m := range []struct {
		name string
		down func(context.Context, int) error
		up   func(context.Context, int) error
	}{
		{"postgres", migratepostgres.Down, migratepostgres.Up},
		{"clickhouse", migrateclickhouse.Down, migrateclickhouse.Up},
	} {
		slog.InfoContext(ctx, "resetting migrations", slog.String("store", m.name))
		if err := m.down(ctx, 0); err != nil {
			return fmt.Errorf("migrate %s down: %w", m.name, err)
		}
		if err := m.up(ctx, 0); err != nil {
			return fmt.Errorf("migrate %s up: %w", m.name, err)
		}
	}
	return nil
}
