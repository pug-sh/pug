// Package fallback constructs the operator's email provider from environment
// configuration.
package fallback

import (
	"context"
	"fmt"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	cloudflaredeps "github.com/pug-sh/pug/internal/deps/email/cloudflare"
	resenddeps "github.com/pug-sh/pug/internal/deps/email/resend"
	sesdeps "github.com/pug-sh/pug/internal/deps/email/ses"
	"github.com/sethvargo/go-envconfig"
)

// ProviderName is the closed set of operator providers selectable via
// PUG_EMAIL_PROVIDER.
type ProviderName string

const (
	ProviderResend     ProviderName = "resend"
	ProviderSES        ProviderName = "ses"
	ProviderCloudflare ProviderName = "cloudflare"
)

func (n ProviderName) Valid() bool {
	switch n {
	case ProviderResend, ProviderSES, ProviderCloudflare:
		return true
	}
	return false
}

type Config struct {
	Name ProviderName `env:"PUG_EMAIL_PROVIDER,default=resend"`
}

// SelectedProvider returns the provider PUG_EMAIL_PROVIDER names, read as
// NewProvider reads it: unset means resend, and a set value counts as it is,
// so a blank, padded or mixed-case one names no provider. Check it with Valid.
func SelectedProvider(ctx context.Context) (ProviderName, error) {
	var cfg Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return "", err
	}
	return cfg.Name, nil
}

// NewProvider builds the operator-configured Provider chosen by
// PUG_EMAIL_PROVIDER (resend | ses | cloudflare).
func NewProvider(ctx context.Context) (coreemail.Provider, error) {
	name, err := SelectedProvider(ctx)
	if err != nil {
		return nil, err
	}
	if !name.Valid() {
		return nil, fmt.Errorf("email: unsupported fallback provider %q (set PUG_EMAIL_PROVIDER to one of: resend, ses, cloudflare)", name)
	}
	switch name {
	case ProviderResend:
		var resendCfg resenddeps.Config
		if err := envconfig.Process(ctx, &resendCfg); err != nil {
			return nil, err
		}
		return resenddeps.New(resendCfg)
	case ProviderSES:
		var sesCfg sesdeps.Config
		if err := envconfig.Process(ctx, &sesCfg); err != nil {
			return nil, err
		}
		return sesdeps.New(ctx, sesCfg)
	case ProviderCloudflare:
		var cloudflareCfg cloudflaredeps.Config
		if err := envconfig.Process(ctx, &cloudflareCfg); err != nil {
			return nil, err
		}
		return cloudflaredeps.New(cloudflareCfg)
	}
	// Unreachable because of Valid() above, but the compiler doesn't know that.
	return nil, fmt.Errorf("email: unsupported fallback provider %q", name)
}
