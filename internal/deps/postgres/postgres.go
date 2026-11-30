package postgres

import (
	"context"
	"log/slog"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

func createPool(ctx context.Context, addr string) (*pgxpool.Pool, error) {
	dbPoolConfig, err := pgxpool.ParseConfig(addr)
	if err != nil {
		slog.ErrorContext(ctx, "unable to parse database URL", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}

	// The full statement starts with sqlc's "-- name: X" header, so the span name
	// says which query ran; otelpgx's default would be only the verb ("SELECT").
	dbPoolConfig.ConnConfig.Tracer = otelpgx.NewTracer(otelpgx.WithFullSQLInSpanName(), otelpgx.WithQuerySpanNamePrefix())

	pool, err := pgxpool.NewWithConfig(ctx, dbPoolConfig)
	if err != nil {
		slog.ErrorContext(ctx, "unable to create connection pool", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	return pool, nil
}

// NewReaderPool creates and returns a new PostgreSQL connection pool for read operations
func NewReaderPool(ctx context.Context, cfg *Config) (*pgxpool.Pool, error) {
	return createPool(ctx, cfg.URL)
}

// NewWriterPool creates and returns a new PostgreSQL connection pool for write operations
func NewWriterPool(ctx context.Context, cfg *Config) (*pgxpool.Pool, error) {
	return createPool(ctx, cfg.URL)
}
