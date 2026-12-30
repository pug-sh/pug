package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/pug-sh/pug/internal/geo"
	"github.com/sethvargo/go-envconfig"
)

type geoConfig struct {
	File string `env:"PUG_GEOIP_FILE"`
}

// newGeoProvider never combines the file with Cloudflare's headers: those usually carry a country,
// so a file used only when they don't would hardly ever add its cities.
func newGeoProvider(ctx context.Context) (geo.Provider, error) {
	var cfg geoConfig
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, err
	}
	if cfg.File == "" {
		slog.InfoContext(ctx, "visitor locations", slog.String("source", "Cloudflare headers"))
		return geo.CloudflareProvider{}, nil
	}
	provider, err := geo.OpenMMDB(cfg.File)
	if err != nil {
		return nil, fmt.Errorf("PUG_GEOIP_FILE: %w", err)
	}
	slog.InfoContext(ctx, "visitor locations", slog.String("source", provider.Database()))
	return provider, nil
}
