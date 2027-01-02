package server

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/core/selfanalytics"
	"github.com/sethvargo/go-envconfig"
)

// newSelfAnalytics returns nil, which sends nothing, unless PUG_SELF_ANALYTICS_PROJECT_ID names a project.
func newSelfAnalytics(ctx context.Context, d *deps) (*selfanalytics.Sender, error) {
	var cfg selfanalytics.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "self analytics", slog.Bool("enabled", cfg.ProjectID != ""))
	return selfanalytics.NewSender(ctx, cfg, d.nats.GetJetStream(), d.pgRo, d.redis.Unwrap()), nil
}
