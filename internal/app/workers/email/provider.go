package email

import (
	"context"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/fallback"
	"github.com/sethvargo/go-envconfig"
)

func newMailer(ctx context.Context) (*coreemail.Service, error) {
	var emailCfg coreemail.Config
	if err := envconfig.Process(ctx, &emailCfg); err != nil {
		return nil, err
	}

	provider, err := fallback.NewProvider(ctx)
	if err != nil {
		return nil, err
	}
	return coreemail.NewService(emailCfg, provider)
}
