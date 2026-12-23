package fallback

import (
	"fmt"
	"os"
	"strings"
	"testing"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/sethvargo/go-envconfig"
)

// setEnv gives every provider its keys and sets env on top. A provider or sender
// setting that env leaves out is unset.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"PUG_EMAIL_PROVIDER", "PUG_ALERT_EMAIL_PROVIDER", "PUG_EMAIL_FROM", "PUG_ALERT_EMAIL_FROM"} {
		// Setenv first, so the old value comes back after the test.
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("Unsetenv %s: %v", key, err)
		}
	}
	for key, value := range map[string]string{
		"PUG_RESEND_API_KEY":              "test-api-key",
		"PUG_SES_REGION":                  "us-east-1",
		"PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID": "test-account",
		"PUG_CLOUDFLARE_EMAIL_API_TOKEN":  "test-token",
		"PUG_DASHBOARD_BASE_URL":          "https://dashboard.example",
		"PUG_EMAIL_REPLY_TO":              "help@example.com",
		"PUG_EMAIL_LOGO_URL":              "https://dashboard.example/logo.png",
	} {
		t.Setenv(key, value)
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func TestNewAlertProvider(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"neither set", nil, "*resend.Provider"},
		{"unset", map[string]string{"PUG_EMAIL_PROVIDER": "ses"}, "*ses.Provider"},
		{"empty", map[string]string{"PUG_EMAIL_PROVIDER": "ses", "PUG_ALERT_EMAIL_PROVIDER": ""}, "*ses.Provider"},
		{"spaces", map[string]string{"PUG_EMAIL_PROVIDER": "cloudflare", "PUG_ALERT_EMAIL_PROVIDER": "  "}, "*cloudflare.Provider"},
		{"its own", map[string]string{"PUG_EMAIL_PROVIDER": "resend", "PUG_ALERT_EMAIL_PROVIDER": "cloudflare"}, "*cloudflare.Provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			provider, err := NewAlertProvider(t.Context())
			if err != nil {
				t.Fatalf("NewAlertProvider: %v", err)
			}
			if got := fmt.Sprintf("%T", provider); got != tc.want {
				t.Fatalf("NewAlertProvider() is a %s, want %s", got, tc.want)
			}
		})
	}
}

// An operator goes and fixes the setting the error names.
func TestNewAlertProviderNamesItsVariable(t *testing.T) {
	cases := []struct {
		name          string
		signIn, alert string
		want          string
	}{
		{"alert provider", "resend", "Cloudflare", `"Cloudflare" (set PUG_ALERT_EMAIL_PROVIDER to one of`},
		{"sign-in provider it falls back to", "Mailgun", "", `"Mailgun" (set PUG_EMAIL_PROVIDER to one of`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{"PUG_EMAIL_PROVIDER": tc.signIn, "PUG_ALERT_EMAIL_PROVIDER": tc.alert})
			_, err := NewAlertProvider(t.Context())
			if err == nil {
				t.Fatal("NewAlertProvider succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

// Sign-in links go out as they always have, whatever the alert settings say.
func TestAlertSettingsLeaveSignInAlone(t *testing.T) {
	setEnv(t, map[string]string{
		"PUG_EMAIL_PROVIDER":       "resend",
		"PUG_EMAIL_FROM":           "noreply@example.com",
		"PUG_ALERT_EMAIL_PROVIDER": "cloudflare",
		"PUG_ALERT_EMAIL_FROM":     "alerts@example.com",
	})
	provider, err := NewProvider(t.Context())
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if got := fmt.Sprintf("%T", provider); got != "*resend.Provider" {
		t.Fatalf("NewProvider() is a %s, want *resend.Provider", got)
	}
	var cfg coreemail.Config
	if err := envconfig.Process(t.Context(), &cfg); err != nil {
		t.Fatalf("envconfig.Process: %v", err)
	}
	if cfg.From != "noreply@example.com" {
		t.Fatalf("From = %q, want noreply@example.com", cfg.From)
	}
}

func TestAlertMailConfig(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		from string
	}{
		{"its own", map[string]string{"PUG_EMAIL_FROM": "noreply@example.com", "PUG_ALERT_EMAIL_FROM": "alerts@example.com"}, "alerts@example.com"},
		{"its own only", map[string]string{"PUG_ALERT_EMAIL_FROM": "alerts@example.com"}, "alerts@example.com"},
		{"padded", map[string]string{"PUG_ALERT_EMAIL_FROM": " alerts@example.com\n"}, "alerts@example.com"},
		{"with a name", map[string]string{"PUG_ALERT_EMAIL_FROM": "Pug Alerts <alerts@example.com>"}, "Pug Alerts <alerts@example.com>"},
		{"unset", map[string]string{"PUG_EMAIL_FROM": "noreply@example.com"}, "noreply@example.com"},
		{"blank", map[string]string{"PUG_EMAIL_FROM": "noreply@example.com", "PUG_ALERT_EMAIL_FROM": " \n"}, "noreply@example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			got, err := AlertMailConfig(t.Context())
			if err != nil {
				t.Fatalf("AlertMailConfig: %v", err)
			}
			want := coreemail.Config{
				DashboardBaseURL: "https://dashboard.example",
				From:             tc.from,
				ReplyTo:          "help@example.com",
				LogoURL:          "https://dashboard.example/logo.png",
			}
			if got != want {
				t.Fatalf("AlertMailConfig() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestAlertMailConfigNeedsASender(t *testing.T) {
	setEnv(t, nil)
	_, err := AlertMailConfig(t.Context())
	if err == nil {
		t.Fatal("AlertMailConfig succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "PUG_EMAIL_FROM") {
		t.Fatalf("error %q does not name PUG_EMAIL_FROM", err)
	}
}

// A provider refuses such a sender for good, so every alert would be lost.
func TestAlertMailConfigRefusesAMalformedSender(t *testing.T) {
	cases := []struct {
		name          string
		signIn, alert string
		want          string // the setting to fix
	}{
		{"no domain", "noreply@example.com", "alerts@", "PUG_ALERT_EMAIL_FROM"},
		{"only a name", "noreply@example.com", "Pug Alerts", "PUG_ALERT_EMAIL_FROM"},
		{"quotes around all of it", "noreply@example.com", `"Pug Alerts <alerts@example.com>"`, "PUG_ALERT_EMAIL_FROM"},
		{"two addresses", "noreply@example.com", "a@example.com, b@example.com", "PUG_ALERT_EMAIL_FROM"},
		{"the sign-in sender it falls back to", "noreply@", "", "PUG_EMAIL_FROM"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{"PUG_EMAIL_FROM": tc.signIn, "PUG_ALERT_EMAIL_FROM": tc.alert})
			_, err := AlertMailConfig(t.Context())
			if err == nil {
				t.Fatal("AlertMailConfig succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.want+" ") {
				t.Fatalf("error %q does not name %s", err, tc.want)
			}
		})
	}
}
