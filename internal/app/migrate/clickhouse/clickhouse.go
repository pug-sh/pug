package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/pressly/goose/v3"
	"github.com/sethvargo/go-envconfig"

	clickhousedeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/schema/clickhouse/migrations"
)

// checkVersion is the version check Up runs; tests swap it.
var checkVersion = clickhousedeps.CheckVersion

func Up(ctx context.Context, num int) error {
	db, provider, err := setup(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// Refuse a server below the floor before applying anything, every time:
	// once 023 is applied nothing is pending, so a ClickHouse rolled back
	// after it would otherwise meet no check at all. Down runs no check, since
	// 023's down only takes the settings off. It rewrites no part, so it is no
	// way back below the floor.
	var version string
	if err := db.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
		return fmt.Errorf("read the ClickHouse version: %w", err)
	}
	if err := checkVersion(ctx, version); err != nil {
		return err
	}

	if num == 0 {
		if _, err := provider.Up(ctx); err != nil {
			return err
		}
		slog.InfoContext(ctx, "applied all clickhouse migrations")
		return nil
	}

	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return err
	}

	if _, err := provider.UpTo(ctx, current+int64(num)); err != nil {
		return err
	}

	slog.InfoContext(ctx, "applied clickhouse migrations", slog.Int("applied_migrations", num))
	return nil
}

func Down(ctx context.Context, num int) error {
	db, provider, err := setup(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if num == 0 {
		if err := pruneOrphanedVersions(ctx, db, provider); err != nil {
			return err
		}
		if _, err := provider.DownTo(ctx, 0); err != nil {
			return err
		}
		slog.InfoContext(ctx, "rolled back all clickhouse migrations")
		return nil
	}

	for range num {
		if _, err := provider.Down(ctx); err != nil {
			return err
		}
	}

	slog.InfoContext(ctx, "rolled back clickhouse migrations", slog.Int("rolled_back_migrations", num))
	return nil
}

// pruneOrphanedVersions removes applied version entries from goose_db_version
// that have no corresponding migration in the provider. This handles the case
// where migration files were deleted or are on a different branch, allowing Down
// to proceed normally from the highest available version.
func pruneOrphanedVersions(ctx context.Context, db *sql.DB, provider *goose.Provider) error {
	var maxAvailable int64
	for _, s := range provider.ListSources() {
		maxAvailable = max(maxAvailable, s.Version)
	}

	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return err
	}

	if current <= maxAvailable {
		return nil
	}

	slog.InfoContext(ctx, "pruning orphaned migration versions",
		slog.Int64("db_version", current),
		slog.Int64("max_available", maxAvailable),
	)
	_, err = db.ExecContext(ctx,
		"DELETE FROM goose_db_version WHERE version_id > ?", maxAvailable)
	return err
}

// setup opens the database and a goose provider over the migrations directory.
// The provider is given the Go migrations, and only those: nothing registered
// with goose's global API is run here.
func setup(ctx context.Context) (*sql.DB, *goose.Provider, error) {
	var cfg clickhousedeps.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, nil, err
	}

	// database/sql, as goose takes it, so this connection skips
	// createConnection's version check. Up runs the same check itself, and so
	// does migration 023, for runners other than Up.
	db, err := clickhousedeps.OpenDB(&cfg)
	if err != nil {
		return nil, nil, err
	}

	wd, err := os.Getwd()
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}

	provider, err := goose.NewProvider(goose.DialectClickHouse, db,
		os.DirFS(filepath.Join(wd, "schema", "clickhouse", "migrations")),
		goose.WithGoMigrations(migrations.Go()...),
		goose.WithDisableGlobalRegistry(true),
		goose.WithVerbose(true))
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, provider, nil
}
