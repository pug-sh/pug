package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/fallback"
)

// Whatever runs `pug start` starts it again only after an exit that isn't 0.
func TestStartExitsOneWhenAPartFails(t *testing.T) {
	if os.Getenv("START_PUG") != "" {
		os.Args = []string{"pug", "start"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartExitsOneWhenAPartFails$")
	// Without a .env or any database, and with NATS where nothing listens, every part fails at once.
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"START_PUG=1", "NATS_URL=nats://127.0.0.1:1"}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "component stopped") {
		t.Errorf("pug start ended with %v, want exit status 1 and the failure logged:\n%s", err, out)
	}
}

func TestFormatInfraHealth(t *testing.T) {
	if got := formatInfraHealth(nil); got != green+"connected"+reset {
		t.Fatalf("connected status = %q", got)
	}

	errMsg := formatInfraHealth(errors.New("connection refused"))
	if !strings.Contains(errMsg, red) || !strings.Contains(errMsg, "connection refused") {
		t.Fatalf("error status = %q", errMsg)
	}
}

func TestProbeInfrastructure_ShowsNoPassword(t *testing.T) {
	for _, tc := range []struct{ env, url, want string }{
		{"DATABASE_URL", "postgres://pug:hunter2@127.0.0.1:1/pug", "127.0.0.1:1/pug"},
		{"DATABASE_URL", "postgres://pug:hunter2#@127.0.0.1:1/pug", "127.0.0.1:1/pug"},
		{"DATABASE_URL", "host=127.0.0.1 port=1 user=pug password=hunter2 dbname=pug", "127.0.0.1:1/pug"},
		{"DATABASE_URL", "postgres://pug:hunter2@127.0.0.1:one/pug", "DATABASE_URL"},
		{"CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/pug?username=pug&password=hunter2", "127.0.0.1:1/pug"},
		{"CLICKHOUSE_URL", "clickhouse://pug:hunter2#@127.0.0.1:1/pug", "CLICKHOUSE_URL"},
		{"NATS_URL", "nats://pug:hunter2@127.0.0.1:1, hunter2@127.0.0.1:2", "NATS_URL"},
		{"NATS_URL", "nats://127.0.0.1:1, 127.0.0.1:2", "127.0.0.1:1,127.0.0.1:2"},
		{"NATS_URL", "nats://127.0.0.1:1234,hunter2@127.0.0.1:1", "NATS_URL"},
		{"NATS_URL", "nats://pug:hunter2#@127.0.0.1:1", "NATS_URL"},
		{"REDIS_URL", "redis://:hunter2@127.0.0.1:1/3", "127.0.0.1:1/3"},
		{"REDIS_URL", "redis://:hunter2#@127.0.0.1:1", "REDIS_URL"},
	} {
		for _, env := range []string{"DATABASE_URL", "CLICKHOUSE_URL", "NATS_URL", "REDIS_URL"} {
			t.Setenv(env, "")
		}
		t.Setenv(tc.env, tc.url)
		got := probeInfrastructure(t.Context())
		if len(got) != 1 {
			t.Fatalf("%s=%s: got %d results, want 1", tc.env, tc.url, len(got))
		}
		health := formatInfraHealth(got[0].err)
		if got[0].address != tc.want || !strings.Contains(health, "unreachable") || strings.Contains(health, "hunter2") {
			t.Errorf("%s=%s: got %s %s, want %s and why it can't be reached", tc.env, tc.url, got[0].address, health, tc.want)
		}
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

	t.Run("ses requires region", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "ses")
		t.Setenv("PUG_SES_REGION", "")
		// The worker takes no region from AWS_REGION.
		t.Setenv("AWS_REGION", "us-east-1")

		enabled, status := emailDevStatus(t.Context())
		if enabled {
			t.Fatal("expected email worker to be disabled")
		}
		if want := "disabled (missing PUG_SES_REGION for ses)"; status != want {
			t.Fatalf("status = %q, want %q", status, want)
		}
	})

	t.Run("ses enabled without app-specific credentials", func(t *testing.T) {
		t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
		t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
		t.Setenv("PUG_EMAIL_PROVIDER", "ses")
		t.Setenv("PUG_SES_REGION", "us-east-1")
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

// An email worker that fails at startup stops the rest of pug dev with it, so
// the launcher starts one only when the worker's own provider would start.
func TestEmailDevStatusAgreesWithWorker(t *testing.T) {
	configured := map[string]string{
		"PUG_RESEND_API_KEY":              "test-api-key",
		"PUG_SES_REGION":                  "us-east-1",
		"PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID": "test-account",
		"PUG_CLOUDFLARE_EMAIL_API_TOKEN":  "test-token",
	}
	t.Setenv("PUG_DASHBOARD_BASE_URL", "https://dashboard.example")
	t.Setenv("PUG_EMAIL_FROM", "noreply@example.com")
	for key, value := range configured {
		t.Setenv(key, value)
	}

	check := func(t *testing.T) {
		t.Helper()
		_, err := fallback.NewProvider(t.Context())
		if enabled, status := emailDevStatus(t.Context()); enabled != (err == nil) {
			t.Errorf("enabled = %v (%s), but the worker's provider gives error %v", enabled, status, err)
		}
	}
	for _, provider := range []string{"resend", "ses", "cloudflare", "", " resend", "Resend", "SES", "Cloudflare"} {
		t.Run(fmt.Sprintf("%q", provider), func(t *testing.T) {
			t.Setenv("PUG_EMAIL_PROVIDER", provider)
			check(t)
			for key := range configured {
				t.Run("without "+key, func(t *testing.T) {
					t.Setenv(key, "")
					check(t)
				})
			}
		})
	}
}

func TestRenderEmailPreviewKinds(t *testing.T) {
	r := coreemail.NewRenderer(coreemail.Brand{ProductName: "Pug", DashboardURL: "https://app.example"})
	for _, kind := range []string{"magic_link", "invite", "traffic_gap", "traffic_source", "week_summary", "week_summary_fewer", "proxy_ready", "proxy_stopped", "proxy_works_again", "name_ready", "name_stopped", "name_works_again"} {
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
