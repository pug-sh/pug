// Package alerts runs one pass of alert emails: it emails a project's people
// about each new traffic gap note, about a source that is sending far more
// visitors than usual, and about how last week went, tries again what an earlier
// pass couldn't send, then returns. Scheduling is the deployment's job (a k8s
// CronJob).
package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"

	"github.com/pug-sh/pug/internal/app/cron"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/fallback"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// passTimeout bounds one pass. The lock is held throughout, so a hang would turn
// every later run into a green no-op. It ends before the next 5-minute run.
const passTimeout = 3 * time.Minute

type config struct {
	Sends      corealerts.Kinds
	APIBaseURL string `env:"PUG_API_BASE_URL"`
}

// Run makes one pass and returns. The error is the CronJob's exit code; lock
// contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/alerts").Start(ctx, "alerts.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	mailer, cfg, err := setup(ctx)
	if err != nil {
		return setupFailed(ctx, "email", err)
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return setupFailed(ctx, "postgres writer pool", err)
	}
	defer pgW.Close()

	svc := corealerts.NewService(pgW)
	err = cron.WithLock(ctx, pgW, cron.JobAlerts, func(ctx context.Context) error {
		_, err := svc.Pass(ctx, mailer, cfg, time.Now().UTC())
		return err
	})
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the alerts lock; nothing to do")
			return nil
		}
		// Each step recorded its own error; this marks the pass's root span.
		slog.ErrorContext(ctx, "alerts pass failed", slogx.Error(err))
		telemetry.RecordErrorOnSpan(span, err)
		return err
	}
	return nil
}

// setup reads the pass's settings and builds its mailer. With every kind of alert
// off, the default, it reads no other setting and returns no mailer.
func setup(ctx context.Context) (corealerts.Mailer, corealerts.PassConfig, error) {
	var cfg config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, corealerts.PassConfig{}, err
	}
	if cfg.Sends == (corealerts.Kinds{}) {
		return nil, corealerts.PassConfig{}, nil
	}
	api, err := apiOrigin(cfg.APIBaseURL)
	if err != nil {
		return nil, corealerts.PassConfig{}, err
	}
	mailCfg, err := fallback.AlertMailConfig(ctx)
	if err != nil {
		return nil, corealerts.PassConfig{}, err
	}
	provider, err := fallback.NewAlertProvider(ctx)
	if err != nil {
		return nil, corealerts.PassConfig{}, err
	}
	mailer, err := coreemail.NewService(mailCfg, provider)
	if err != nil {
		return nil, corealerts.PassConfig{}, err
	}
	// Alerts fall back to sign-in email's provider and sender, so a misspelled
	// setting shows only here and in the provider's own line.
	slog.InfoContext(ctx, "alert emails are on", slog.String("from", mailCfg.From), slog.String("api_base_url", api))
	return mailer, corealerts.PassConfig{
		Sends:            cfg.Sends,
		APIBaseURL:       api,
		DashboardBaseURL: strings.TrimRight(mailCfg.DashboardBaseURL, "/"),
	}, nil
}

// apiOrigin returns the origin the unsubscribe links are under, with no slash at
// its end. An alert must not go out without one. Plain http is for development
// alone, as on the server: a mail app's unsubscribe button needs https.
func apiOrigin(raw string) (string, error) {
	origin := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u, err := url.Parse(origin); err == nil && u.Hostname() != "" && origin == u.Scheme+"://"+u.Host {
		host := u.Hostname()
		if u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1") {
			return origin, nil
		}
	}
	return "", fmt.Errorf("PUG_ALERT_EMAILS_ENABLED, PUG_TRAFFIC_SOURCE_EMAILS_ENABLED or PUG_WEEKLY_EMAILS_ENABLED is on, so PUG_API_BASE_URL must be the server's https origin, such as https://api.example.com, with no path, or http on localhost or 127.0.0.1 for development (got %q)", raw)
}

// setupFailed reports a dependency that would not come up. Wrapped so main's
// stderr line, printed after telemetry shut down, still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("alerts pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "alerts pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
