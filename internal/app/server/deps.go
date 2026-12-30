package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/otelconnect"
	"github.com/jackc/pgx/v5/pgxpool"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	"github.com/pug-sh/pug/internal/core/authz"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/redis"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
)

type deps struct {
	authz           *authz.Authorizer
	ch              *chdb.Conn
	closeOtel       func(context.Context) error
	corsOrigins     []string
	jwtKey          []byte
	nats            *nats.NATSClient
	otelInterceptor *otelconnect.Interceptor
	payments        *corebilling.Payments
	recordings      *s3store.Store // session replay's file storage; nil when none is configured
	pgRo            *pgxpool.Pool
	pgW             *pgxpool.Pool
	redis           *redis.Client
	port            string
	drainDelay      time.Duration
	demoEnabled     bool
	billing         corebilling.Config
	dashboardURL    string
	alertEmails     corealerts.Kinds
	releaseNotes    bool
	crawlerRanges   bool
	insights        coreinsights.Config
	profiles        coreprofiles.Config
}

// close shuts down all deps. OTel must shut down last: it owns the slog backend,
// so earlier components' shutdown logs are still captured. Cancellation is
// stripped from ctx so cleanup isn't aborted by a cancelled signal context.
func (d *deps) close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	d.pgRo.Close()
	d.pgW.Close()
	if d.nats != nil {
		d.nats.Close()
	}
	if d.redis != nil {
		d.redis.Close(ctx)
	}
	if d.ch != nil {
		if err := d.ch.Close(); err != nil {
			slog.ErrorContext(ctx, "failed to close clickhouse", slogx.Error(err)) // puglint:exempt (no span at shutdown)
		}
	}
	if d.closeOtel != nil {
		if err := d.closeOtel(ctx); err != nil {
			slog.ErrorContext(ctx, "failed to shutdown telemetry", slogx.Error(err)) // puglint:exempt (nothing left to record it on)
		}
	}
}

func newDeps(ctx context.Context) (*deps, error) {
	var closers []func()
	success := false
	defer func() {
		if !success {
			for _, closer := range slices.Backward(closers) {
				closer()
			}
		}
	}()

	otelInterceptor, closeOtel, err := telemetry.NewOtelInterceptor(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to initialize telemetry", slogx.Error(err)) // puglint:exempt (nothing to record it on yet)
		return nil, err
	}
	closers = append(closers, func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := closeOtel(rollbackCtx); err != nil {
			slog.ErrorContext(rollbackCtx, "failed to close otel during rollback", slogx.Error(err)) // puglint:exempt (nothing left to record it on)
		}
	})

	var serverCfg config
	if err := envconfig.Process(ctx, &serverCfg); err != nil {
		return nil, err
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return nil, err
	}

	pgRo, err := postgres.NewReaderPool(ctx, &pgCfg)
	if err != nil {
		return nil, err
	}
	closers = append(closers, pgRo.Close)

	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return nil, err
	}
	closers = append(closers, pgW.Close)

	// pgxpool connects lazily, so ping once: an unreachable Postgres then fails
	// startup and stalls a rollout, as Redis and ClickHouse do. Both pools share a URL.
	pingCtx, cancelPing := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPing()
	if err := pgW.Ping(pingCtx); err != nil {
		slog.ErrorContext(ctx, "unable to ping postgres", slogx.Error(err)) // puglint:exempt (no span at startup)
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	natsClient, err := nats.New(ctx)
	if err != nil {
		return nil, err
	}
	closers = append(closers, natsClient.Close)

	var redisCfg redis.Config
	if err := envconfig.Process(ctx, &redisCfg); err != nil {
		return nil, err
	}

	redisClient, err := redis.NewFromConfig(ctx, &redisCfg)
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		redisClient.Close(rollbackCtx)
	})

	var chCfg chdb.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return nil, err
	}

	chConn, err := chdb.NewReaderPool(ctx, &chCfg)
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() {
		if err := chConn.Close(); err != nil {
			slog.ErrorContext(ctx, "failed to close clickhouse during rollback", slogx.Error(err)) // puglint:exempt (no span at startup)
		}
	})

	// Declared in the core package rather than in config above, so `pug billing`
	// can read the same switch without importing the server.
	var billingCfg corebilling.Config
	if err := envconfig.Process(ctx, &billingCfg); err != nil {
		return nil, err
	}

	// Nil when no provider is configured, which is a supported mode: only the buy
	// button is missing. An unrecognised name fails startup.
	payments, err := newPayments(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments provider: %w", err)
	}

	// Nil when no storage is configured, which is a supported mode: session replay
	// is unavailable. A partial configuration fails startup.
	var recordingsCfg s3store.Config
	if err := envconfig.Process(ctx, &recordingsCfg); err != nil {
		return nil, err
	}
	recordings, err := s3store.New(ctx, recordingsCfg)
	if err != nil {
		return nil, fmt.Errorf("recordings storage: %w", err)
	}

	// Authorization policy is built from static in-code rules; it has no I/O or
	// lifecycle, so it is constructed here and injected like any other dep. A
	// malformed policy fails startup via this error (no panic, no global).
	authorizer, err := authz.NewAuthorizer()
	if err != nil {
		return nil, err
	}

	success = true
	return &deps{
		authz:           authorizer,
		ch:              chConn,
		closeOtel:       closeOtel,
		corsOrigins:     strings.Split(serverCfg.CORSOrigins, ","),
		jwtKey:          []byte(serverCfg.JWTKey),
		nats:            natsClient,
		otelInterceptor: otelInterceptor,
		payments:        payments,
		recordings:      recordings,
		pgRo:            pgRo,
		pgW:             pgW,
		redis:           redisClient,
		port:            serverCfg.Port,
		drainDelay:      serverCfg.DrainDelay,
		demoEnabled:     serverCfg.DemoEnabled,
		billing:         billingCfg,
		dashboardURL:    serverCfg.DashboardBaseURL,
		alertEmails:     serverCfg.AlertEmails,
		releaseNotes:    serverCfg.ReleaseNotesEnabled,
		crawlerRanges:   serverCfg.CrawlerRangesEnabled,
		insights:        serverCfg.Insights,
		profiles:        serverCfg.Profiles,
	}, nil
}

// recordingsStore is the store as the recordings services take it: nil when none
// is configured. A nil *s3store.Store passed straight through would be a non-nil
// interface, and they would read storage as configured.
func recordingsStore(s *s3store.Store) corerecordings.Store {
	if s == nil {
		return nil
	}
	return s
}
