package server

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/core/affiliates"
	"github.com/pug-sh/pug/internal/deps/endorsely"
	"github.com/sethvargo/go-envconfig"
)

// newAffiliates returns nil, the program off, unless Endorsely is configured. The
// server only stores referrals; `pug cron affiliates` reports them.
func newAffiliates(ctx context.Context, pgW *pgxpool.Pool) (*affiliates.Service, error) {
	var cfg endorsely.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, err
	}
	client, err := endorsely.New(cfg)
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "affiliate program", slog.Bool("enabled", client != nil))
	if client == nil {
		return nil, nil
	}
	return affiliates.NewService(pgW), nil
}
