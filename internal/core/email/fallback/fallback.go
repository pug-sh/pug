// Package fallback constructs the operator's email provider from environment
// configuration.
package fallback

import (
	"context"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	cloudflaredeps "github.com/pug-sh/pug/internal/deps/email/cloudflare"
	resenddeps "github.com/pug-sh/pug/internal/deps/email/resend"
	sesdeps "github.com/pug-sh/pug/internal/deps/email/ses"
	"github.com/sethvargo/go-envconfig"
)

// ProviderName is the closed set of operator providers selectable via
// PUG_EMAIL_PROVIDER and PUG_ALERT_EMAIL_PROVIDER.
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
	return newProvider(ctx, name, "PUG_EMAIL_PROVIDER")
}

// alertConfig is what alert emails may set apart from sign-in email. A blank
// value counts as unset.
type alertConfig struct {
	Provider ProviderName `env:"PUG_ALERT_EMAIL_PROVIDER"`
	From     string       `env:"PUG_ALERT_EMAIL_FROM"`
}

// NewAlertProvider builds the Provider alert emails go through:
// PUG_ALERT_EMAIL_PROVIDER's, or NewProvider's when that is unset. Once someone
// marks an email as spam, Resend sends them nothing more from the whole team, and
// SES nothing more from the account's whole region unless told otherwise. With
// either one for both, a complaint about an alert also stops their sign-in links.
func NewAlertProvider(ctx context.Context) (coreemail.Provider, error) {
	var cfg alertConfig
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(cfg.Provider)) == "" {
		return NewProvider(ctx)
	}
	return newProvider(ctx, cfg.Provider, "PUG_ALERT_EMAIL_PROVIDER")
}

// AlertMailConfig reads the email config with PUG_ALERT_EMAIL_FROM as the sender
// when that is set. PUG_EMAIL_FROM is then not needed. It refuses a sender that
// isn't an address, since a provider would refuse every alert from it for good.
func AlertMailConfig(ctx context.Context) (coreemail.Config, error) {
	var alert alertConfig
	if err := envconfig.Process(ctx, &alert); err != nil {
		return coreemail.Config{}, err
	}
	env, variable := envconfig.OsLookuper(), "PUG_EMAIL_FROM"
	if from := strings.TrimSpace(alert.From); from != "" {
		env = envconfig.MultiLookuper(envconfig.MapLookuper(map[string]string{"PUG_EMAIL_FROM": from}), env)
		variable = "PUG_ALERT_EMAIL_FROM"
	}
	var cfg coreemail.Config
	if err := envconfig.ProcessWith(ctx, &envconfig.Config{Target: &cfg, Lookuper: env}); err != nil {
		return coreemail.Config{}, err
	}
	if _, err := mail.ParseAddress(cfg.From); err != nil {
		return coreemail.Config{}, fmt.Errorf("email: %s must be an address such as alerts@example.com or Pug <alerts@example.com> (got %q): %w", variable, cfg.From, err)
	}
	return cfg, nil
}

// newProvider builds the named Provider. variable is the setting that named it,
// for the error or the log line an operator reads.
func newProvider(ctx context.Context, name ProviderName, variable string) (coreemail.Provider, error) {
	if !name.Valid() {
		return nil, fmt.Errorf("email: unsupported fallback provider %q (set %s to one of: resend, ses, cloudflare)", name, variable)
	}
	slog.InfoContext(ctx, "email provider", slog.String("provider", string(name)), slog.String("setting", variable))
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
