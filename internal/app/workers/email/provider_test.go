package email

import (
	"context"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/email/fallback"
	cloudflaredeps "github.com/pug-sh/pug/internal/deps/email/cloudflare"
	resenddeps "github.com/pug-sh/pug/internal/deps/email/resend"
	sesdeps "github.com/pug-sh/pug/internal/deps/email/ses"
)

func TestNewFallbackProviderResend(t *testing.T) {
	t.Setenv("PUG_EMAIL_PROVIDER", "resend")
	t.Setenv("PUG_RESEND_API_KEY", "test-api-key")

	provider, err := fallback.NewProvider(context.Background())
	if err != nil {
		t.Fatalf("fallback.NewProvider: %v", err)
	}
	if _, ok := provider.(*resenddeps.Provider); !ok {
		t.Fatalf("expected *resend.Provider, got %T", provider)
	}
}

func TestNewFallbackProviderUnsupported(t *testing.T) {
	t.Setenv("PUG_EMAIL_PROVIDER", "unknown")

	_, err := fallback.NewProvider(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), `unsupported fallback provider "unknown"`) {
		t.Fatalf("expected provider name in error, got %v", err)
	}
}

func TestNewFallbackProviderSES(t *testing.T) {
	t.Setenv("PUG_EMAIL_PROVIDER", "ses")
	t.Setenv("PUG_SES_REGION", "us-east-1")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")

	provider, err := fallback.NewProvider(context.Background())
	if err != nil {
		t.Fatalf("fallback.NewProvider: %v", err)
	}
	if _, ok := provider.(*sesdeps.Provider); !ok {
		t.Fatalf("expected *ses.Provider, got %T", provider)
	}
}

func TestNewFallbackProviderCloudflare(t *testing.T) {
	t.Setenv("PUG_EMAIL_PROVIDER", "cloudflare")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "test-account")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", "test-token")

	provider, err := fallback.NewProvider(context.Background())
	if err != nil {
		t.Fatalf("fallback.NewProvider: %v", err)
	}
	if _, ok := provider.(*cloudflaredeps.Provider); !ok {
		t.Fatalf("expected *cloudflare.Provider, got %T", provider)
	}
}

func TestNewFallbackProviderCloudflareNeedsToken(t *testing.T) {
	t.Setenv("PUG_EMAIL_PROVIDER", "cloudflare")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "test-account")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", "")

	_, err := fallback.NewProvider(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "PUG_CLOUDFLARE_EMAIL_API_TOKEN") {
		t.Fatalf("expected the missing variable in the error, got %v", err)
	}
}
