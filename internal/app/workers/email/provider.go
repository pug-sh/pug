package email

import (
	"context"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/fallback"
	"github.com/sethvargo/go-envconfig"
)

// Override in tests.
var fallbackProviderFactory = fallback.NewProvider

// newMailer never uses an org's own provider: every email the worker sends
// signs someone in, and an org's admins can read what their provider sends.
func newMailer(ctx context.Context) (*coreemail.Service, error) {
	var emailCfg coreemail.Config
	if err := envconfig.Process(ctx, &emailCfg); err != nil {
		return nil, err
	}

	fallback, err := fallbackProviderFactory(ctx)
	if err != nil {
		return nil, err
	}
	return coreemail.NewService(emailCfg, fallback)
}
