// Package endpoints runs one pass over the proxies on customers' own sites and the names on their domains, then returns
// (docs/architecture/own-domain.md). It has people emailed when one begins to work, stops or works again, and has Cloudflare
// delete the names that nobody needs any more. Scheduling is the deployment's job (a k8s CronJob).
package endpoints

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/cron"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// passTimeout bounds one pass, so that it is over before the next one is due. The lock is held throughout, so a hang would turn
// every later run into a green no-op.
const passTimeout = 4 * time.Minute

type config struct {
	Endpoints coreendpoints.Config
	// The server's own, with which it signs its answers.
	JWTKey     string `env:"PUG_JWT_SECRET_KEY"`
	APIBaseURL string `env:"PUG_API_BASE_URL"`
}

// Run makes one pass and returns. The error is the CronJob's exit code; lock contention is not a failure.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	// Before config and pools: RecordError resolves to the noop span until a root
	// span exists, and setup is where a misconfigured deployment fails.
	ctx, span := otel.Tracer("cron/endpoints").Start(ctx, "endpoints.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var cfg config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return setupFailed(ctx, "config", err)
	}
	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return fmt.Errorf("endpoints pass setup: postgres writer pool: %w", err) // The pool recorded it.
	}
	defer pgW.Close()

	err = cron.WithLock(ctx, pgW, cron.JobEndpoints, func(ctx context.Context) error { return pass(ctx, cfg, pgW) })
	if err != nil {
		if errors.Is(err, cron.ErrLockHeld) {
			slog.InfoContext(ctx, "another pass holds the endpoints lock; nothing to do")
			return nil
		}
		slog.ErrorContext(ctx, "endpoints pass failed", slogx.Error(err)) // puglint:exempt (recorded where it arose)
		return err
	}
	return nil
}

// pass needs nothing but Postgres while nothing is due, as on every server without a proxy or a name.
func pass(ctx context.Context, cfg config, pgW *pgxpool.Pool) error {
	now := time.Now()
	prover, err := coreendpoints.NewProver([]byte(cfg.JWTKey))
	if err != nil {
		return setupFailed(ctx, "secret", err)
	}
	checker, err := coreendpoints.NewChecker(prover, cfg.Endpoints)
	if err != nil {
		return setupFailed(ctx, "names", err)
	}
	due, err := coreendpoints.ListDue(ctx, pgW, checker)
	if err != nil {
		return err
	}
	switch {
	case len(due.Endpoints) > 0 || len(due.Names) > 0:
		err = do(ctx, cfg, pgW, checker, due, now)
	case cfg.JWTKey == "":
		// Not marked as a run, or Settings would promise checks that can't be made.
		slog.WarnContext(ctx, "PUG_JWT_SECRET_KEY isn't set for this job, so it couldn't check a proxy if there were one")
		return nil
	}
	return ran(ctx, pgW, now, err)
}

// ran notes that the job has run, unless err says that it couldn't do its work. While only Cloudflare fails, the job fails
// too, but what Settings promises about it holds.
func ran(ctx context.Context, pgW *pgxpool.Pool, now time.Time, err error) error {
	if err != nil && !errors.Is(err, coreendpoints.ErrNamesWait) {
		return err
	}
	return errors.Join(err, cron.NewState(pgW, pgW, cron.JobEndpoints).MarkRun(ctx, cron.TaskCheckEndpoints, now))
}

func do(ctx context.Context, cfg config, pgW *pgxpool.Pool, checker coreendpoints.Checker, due coreendpoints.Due, now time.Time) error {
	if cfg.JWTKey == "" {
		return setupFailed(ctx, "secret", errors.New("PUG_JWT_SECRET_KEY must be the server's, or no proxy can be told from one that leads to another pug"))
	}
	nc, err := natsdeps.New(ctx)
	if err != nil {
		return setupFailed(ctx, "nats", err)
	}
	defer nc.Close()
	queue := func(ctx context.Context, job *emailworkerv1.EmailJob) error {
		data, err := proto.Marshal(job)
		if err != nil {
			return err
		}
		return nc.Publish(ctx, natsdeps.MiscEmailJobsSubject, data)
	}
	_, err = coreendpoints.NewWatcher(pgW, checker, cfg.APIBaseURL, queue).Pass(ctx, due, now)
	return err
}

// setupFailed reports a dependency that would not come up. Wrapped so main's stderr line, printed after telemetry shut down,
// still names the step.
func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("endpoints pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "endpoints pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
