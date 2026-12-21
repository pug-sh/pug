package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	coreemail "github.com/pug-sh/pug/internal/core/email"
)

func TestFormatInfraHealth(t *testing.T) {
	if got := formatInfraHealth(nil); got != green+"connected"+reset {
		t.Fatalf("connected status = %q", got)
	}

	errMsg := formatInfraHealth(errors.New("connection refused"))
	if !strings.Contains(errMsg, red) || !strings.Contains(errMsg, "connection refused") {
		t.Fatalf("error status = %q", errMsg)
	}
}

func TestShortProbeError(t *testing.T) {
	if got := shortProbeError(context.DeadlineExceeded); got != "timeout" {
		t.Fatalf("deadline = %q, want timeout", got)
	}

	long := strings.Repeat("x", 100)
	if got := shortProbeError(errors.New(long)); len(got) != 80 {
		t.Fatalf("truncated length = %d, want 80", len(got))
	}

	if got := shortProbeError(errors.New("first line\nsecond line")); got != "first line" {
		t.Fatalf("first line only = %q", got)
	}
}

func TestEmailDevStatus(t *testing.T) {
	t.Run("missing dashboard base URL", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_RESEND_API_KEY", "test-api-key")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := "disabled (missing PUG_DASHBOARD_BASE_URL)"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("default resend requires API key", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		// Unset, not blank: the default covers only an unset variable.
		t.Setenv("PUG_EMAIL_PROVIDER", "")
		if err := os.Unsetenv("PUG_EMAIL_PROVIDER"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PUG_RESEND_API_KEY", "")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := "disabled (missing PUG_RESEND_API_KEY for resend)"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("resend enabled when configured", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "resend")
		t.Setenv("PUG_RESEND_API_KEY", "test-api-key")

		enabled, status := emailDevStatus(t.Context())
		if !enabled {
			t.Fatal("expected email worker to be enabled")
		}
		if want := "email"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("ses enabled without app-specific credentials", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "ses")
		t.Setenv("PUG_RESEND_API_KEY", "")

		enabled, status := emailDevStatus(t.Context())
		if !enabled {
			t.Fatal("expected email worker to be enabled")
		}
		if want := "email"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("cloudflare requires account ID", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "cloudflare")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", "test-token")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := "disabled (missing PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID for cloudflare)"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	// A blank value is missing, as the provider itself reads it.
	t.Run("cloudflare requires API token", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "cloudflare")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "test-account")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", " \n")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := "disabled (missing PUG_CLOUDFLARE_EMAIL_API_TOKEN for cloudflare)"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("cloudflare enabled when configured", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "cloudflare")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "test-account")
		t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", "test-token")

		enabled, status := emailDevStatus(t.Context())
		if !enabled {
			t.Fatal("expected email worker to be enabled")
		}
		if want := "email"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("unsupported provider is disabled", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "mailgun")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := `disabled (unsupported provider "mailgun")`; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})
}

// The worker takes PUG_EMAIL_PROVIDER as it is, so the launcher must too: a
// value the worker refuses stops it at startup, and with it all of pug dev.
func TestEmailDevStatusReadsProviderAsWorker(t *testing.T) {
	t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
	t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
	t.Setenv("PUG_RESEND_API_KEY", "test-api-key")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID", "test-account")
	t.Setenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN", "test-token")

	cases := map[string]bool{
		"resend":     true,
		"ses":        true,
		"cloudflare": true,
		// The worker's default covers only an unset variable.
		"":           false,
		" resend":    false,
		"Resend":     false,
		"SES":        false,
		"Cloudflare": false,
	}
	for value, want := range cases {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			t.Setenv("PUG_EMAIL_PROVIDER", value)
			if enabled, status := emailDevStatus(t.Context()); enabled != want {
				t.Fatalf("enabled = %v (%s), want %v", enabled, status, want)
			}
		})
	}
}

func TestRenderEmailPreviewKinds(t *testing.T) {
	r := coreemail.NewRenderer(coreemail.Brand{ProductName: "Pug", DashboardURL: "https://app.example"})
	for _, kind := range []string{"magic_link", "invite"} {
		html, text, err := renderEmailPreview(context.Background(), r, kind, "https://app.example/x")
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if html == "" || text == "" {
			t.Fatalf("%s: empty render (html=%d bytes, text=%d bytes)", kind, len(html), len(text))
		}
	}
}

func TestRenderEmailPreviewUnknownKind(t *testing.T) {
	r := coreemail.NewRenderer(coreemail.Brand{ProductName: "Pug"})
	if _, _, err := renderEmailPreview(context.Background(), r, "bogus", "https://app.example/x"); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestRunMigrateSteps(t *testing.T) {
	var ran []string
	step := func(name string, err error) migrateStep {
		return migrateStep{name: name, run: func(context.Context) error {
			ran = append(ran, name)
			return err
		}}
	}

	t.Run("runs every step in order", func(t *testing.T) {
		ran = nil
		err := runMigrateSteps(context.Background(), []migrateStep{
			step("postgres", nil), step("nats", nil), step("clickhouse", nil),
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got := strings.Join(ran, ","); got != "postgres,nats,clickhouse" {
			t.Fatalf("ran = %s, want postgres,nats,clickhouse", got)
		}
	})

	t.Run("stops at the first failure and names the step", func(t *testing.T) {
		ran = nil
		boom := errors.New("connection refused")
		err := runMigrateSteps(context.Background(), []migrateStep{
			step("postgres", nil), step("nats", boom), step("clickhouse", nil),
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want it to wrap %v", err, boom)
		}
		if !strings.Contains(err.Error(), "nats") {
			t.Fatalf("err = %q, want it to name the nats step", err)
		}
		if got := strings.Join(ran, ","); got != "postgres,nats" {
			t.Fatalf("ran = %s, want postgres,nats (clickhouse must not run)", got)
		}
	})
}

func TestMigrateAllStepsOrder(t *testing.T) {
	var names []string
	for _, s := range migrateAllSteps {
		names = append(names, s.name)
	}
	if got := strings.Join(names, ","); got != "postgres,nats,clickhouse" {
		t.Fatalf("migrateAllSteps = %s, want postgres,nats,clickhouse", got)
	}
}
