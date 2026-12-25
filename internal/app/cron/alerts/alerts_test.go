package alerts

import (
	"bytes"
	"log/slog"
	"maps"
	"os"
	"strings"
	"testing"

	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// setEnv leaves only env of the settings a pass reads, whatever the machine has.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{
		"PUG_ALERT_EMAILS_ENABLED", "PUG_TRAFFIC_SOURCE_EMAILS_ENABLED", "PUG_WEEKLY_EMAILS_ENABLED",
		"PUG_ALERT_EMAIL_PROVIDER", "PUG_ALERT_EMAIL_FROM", "PUG_API_BASE_URL", "PUG_DASHBOARD_BASE_URL",
		"PUG_EMAIL_FROM", "PUG_EMAIL_PROVIDER", "PUG_RESEND_API_KEY",
	} {
		t.Setenv(key, "") // Puts back what was there when the test ends.
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
}

// on is the environment of a job that sends, with overrides.
func on(overrides map[string]string) map[string]string {
	env := map[string]string{
		"PUG_ALERT_EMAILS_ENABLED": "true",
		"PUG_API_BASE_URL":         "https://api.example.com",
		"PUG_DASHBOARD_BASE_URL":   "https://app.example.com",
		"PUG_EMAIL_FROM":           "noreply@example.com",
		"PUG_EMAIL_PROVIDER":       "resend",
		"PUG_RESEND_API_KEY":       "re_test",
	}
	maps.Copy(env, overrides)
	return env
}

func TestSetup(t *testing.T) {
	want := corealerts.PassConfig{
		Sends:            corealerts.Kinds{TrafficGap: true},
		APIBaseURL:       "https://api.example.com",
		DashboardBaseURL: "https://app.example.com",
	}
	sources, weeks, both := want, want, want
	sources.Sends = corealerts.Kinds{TrafficSource: true}
	weeks.Sends = corealerts.Kinds{WeekSummary: true}
	both.Sends = corealerts.Kinds{TrafficGap: true, TrafficSource: true}
	local, localIP := want, want
	local.APIBaseURL = "http://localhost:3000"
	localIP.APIBaseURL = "http://127.0.0.1:3000"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want corealerts.PassConfig
	}{
		{"off, with nothing set", nil, corealerts.PassConfig{}},
		{"off, with a provider that can't be built", map[string]string{"PUG_EMAIL_PROVIDER": "pigeon"}, corealerts.PassConfig{}},
		{"on", on(nil), want},
		{"on for sources alone", on(map[string]string{
			"PUG_ALERT_EMAILS_ENABLED": "false", "PUG_TRAFFIC_SOURCE_EMAILS_ENABLED": "true",
		}), sources},
		{"on for the weekly email alone", on(map[string]string{
			"PUG_ALERT_EMAILS_ENABLED": "false", "PUG_WEEKLY_EMAILS_ENABLED": "true",
		}), weeks},
		{"on for both", on(map[string]string{"PUG_TRAFFIC_SOURCE_EMAILS_ENABLED": "true"}), both},
		{"on, with trailing slashes", on(map[string]string{
			"PUG_API_BASE_URL": "https://api.example.com/", "PUG_DASHBOARD_BASE_URL": "https://app.example.com/",
		}), want},
		{"on, in local development", on(map[string]string{"PUG_API_BASE_URL": "http://localhost:3000"}), local},
		{"on, in local development by address", on(map[string]string{"PUG_API_BASE_URL": "http://127.0.0.1:3000"}), localIP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			mailer, got, err := setup(t.Context())
			if err != nil || got != tc.want {
				t.Fatalf("setup = %+v, %v, want %+v", got, err, tc.want)
			}
			if sends := tc.want.Sends != (corealerts.Kinds{}); (mailer != nil) != sends {
				t.Fatalf("mailer = %v for a job that sends = %t", mailer, sends)
			}
		})
	}
}

func TestSetupRefuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override map[string]string
		names    string
	}{
		{"no API URL", map[string]string{"PUG_API_BASE_URL": ""}, "PUG_API_BASE_URL"},
		{"an API URL with no scheme", map[string]string{"PUG_API_BASE_URL": "api.example.com"}, "PUG_API_BASE_URL"},
		{"an API URL with a path", map[string]string{"PUG_API_BASE_URL": "https://api.example.com/v1"}, "PUG_API_BASE_URL"},
		{"an API URL with only a port", map[string]string{"PUG_API_BASE_URL": "https://:443"}, "PUG_API_BASE_URL"},
		{"another scheme", map[string]string{"PUG_API_BASE_URL": "ftp://api.example.com"}, "PUG_API_BASE_URL"},
		{"plain http, which has no unsubscribe button", map[string]string{"PUG_API_BASE_URL": "http://api.example.com"}, "PUG_API_BASE_URL"},
		{"plain http on a lookalike", map[string]string{"PUG_API_BASE_URL": "http://localhost.example.com"}, "PUG_API_BASE_URL"},
		{"no dashboard URL", map[string]string{"PUG_DASHBOARD_BASE_URL": ""}, "dashboard base URL"},
		{"an unknown provider", map[string]string{"PUG_ALERT_EMAIL_PROVIDER": "pigeon"}, "PUG_ALERT_EMAIL_PROVIDER"},
		{"a sender that isn't an address", map[string]string{"PUG_ALERT_EMAIL_FROM": "alerts@"}, "PUG_ALERT_EMAIL_FROM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, on(tc.override))
			if _, _, err := setup(t.Context()); err == nil || !strings.Contains(err.Error(), tc.names) {
				t.Fatalf("setup: %v, want an error naming %s", err, tc.names)
			}
		})
	}
}

// A misspelled setting isn't an error: alerts then go out as sign-in email does,
// and only this log line says so.
func TestSetupLogsWhereAlertsComeFrom(t *testing.T) {
	var logged bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))

	setEnv(t, on(map[string]string{"PUG_ALERT_EMAIL_PROVIDR": "ses", "PUG_ALERT_EMAIL_FROM": "alerts@example.com"}))
	if _, _, err := setup(t.Context()); err != nil {
		t.Fatalf("setup: %v", err)
	}
	for _, want := range []string{"provider=resend", "setting=PUG_EMAIL_PROVIDER", "from=alerts@example.com"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log lacks %q: %s", want, logged.String())
		}
	}
}

func TestRunPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	for _, enabled := range []string{"false", "true"} {
		setEnv(t, on(map[string]string{"PUG_ALERT_EMAILS_ENABLED": enabled}))
		if err := Run(t.Context()); err != nil {
			t.Fatalf("Run with alerts enabled = %s: %v", enabled, err)
		}
	}
	setEnv(t, on(map[string]string{"PUG_API_BASE_URL": ""}))
	if err := Run(t.Context()); err == nil {
		t.Fatal("Run without PUG_API_BASE_URL succeeded, and its emails would have no unsubscribe link")
	}
}
