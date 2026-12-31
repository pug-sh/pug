package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/pressly/goose/v3"
	"github.com/sethvargo/go-envconfig"

	clickhousedeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/schema/clickhouse/migrations"
)

// maxTime is for all of an Up or Down, and far off. Without a deadline the driver
// gives up on a statement after five minutes.
const maxTime = 24 * time.Hour

func Up(ctx context.Context, num int) error {
	ctx, cancel := context.WithTimeout(ctx, maxTime)
	defer cancel()
	db, provider, err := setup(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// One by one. For all that it applies at once, goose keeps a single connection, which has
	// nothing to do while a migration in Go works on others. ClickHouse closes it after an hour.
	applied := 0
	for num == 0 || applied < num {
		_, err := provider.UpByOne(ctx)
		if errors.Is(err, goose.ErrNoNextVersion) {
			break
		}
		if err != nil {
			return err
		}
		applied++
	}

	slog.InfoContext(ctx, "applied clickhouse migrations", slog.Int("applied_migrations", applied))
	return nil
}

func Down(ctx context.Context, num int) error {
	ctx, cancel := context.WithTimeout(ctx, maxTime)
	defer cancel()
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

	opts, err := ch.ParseDSN(cfg.URL)
	if err != nil {
		return nil, nil, err
	}
	// The driver refuses a connection that is an hour old, between two statements of a
	// migration too.
	opts.ConnMaxLifetime = maxTime
	db := ch.OpenDB(opts)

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
