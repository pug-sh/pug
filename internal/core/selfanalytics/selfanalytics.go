// Package selfanalytics tells one of pug's own projects about pug's customers, from the sign-up to a paid plan
// (docs/architecture/self-analytics.md). Without the project's id in the settings, it does nothing.
package selfanalytics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// Config names the project that gets the events, one on this same server.
type Config struct {
	ProjectID string `env:"PUG_SELF_ANALYTICS_PROJECT_ID"`
}

// reader is *insights.Executor, which runs a query within limits.
type reader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// Service is the job's part: it reads what pug has stored and tells of what the project hasn't heard yet.
type Service struct {
	projectID string
	pg        *pgxpool.Pool
	reads     *dbread.Queries
	writes    *dbwrite.Queries
	ents      *entitlement.Service
	ch        reader
	publisher *coreevents.Publisher
}

// NewService takes a pool that can write, since the marks of what was told have to be read as they are now.
func NewService(cfg Config, pg *pgxpool.Pool, ents *entitlement.Service, ch reader, js jetstream.JetStream) *Service {
	return &Service{
		projectID: cfg.ProjectID,
		pg:        pg,
		reads:     dbread.New(pg),
		writes:    dbwrite.New(pg),
		ents:      ents,
		ch:        ch,
		publisher: coreevents.NewPublisher(js),
	}
}

// findTime is what the steps that look for news have together. The rest of the job's 3 minutes is for sending, however slow one of them is.
const findTime = 2 * time.Minute

// Pass tells the project what it wasn't told yet. A step that fails doesn't stop the others, and the next pass tries it again.
func (s *Service) Pass(ctx context.Context) error {
	if _, err := s.reads.GetProjectByID(ctx, s.projectID); err != nil {
		return failed(ctx, "find the project that gets the events", err)
	}
	found := s.find(ctx)
	sent, err := s.send(ctx)
	err = errors.Join(found, err)
	slog.InfoContext(ctx, "self analytics pass", slog.Int("sent", sent), slog.Bool("failed", err != nil))
	return err
}

// find puts what the project wasn't told yet into the outbox. First events come last, since only they need ClickHouse.
func (s *Service) find(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, findTime)
	defer cancel()
	return errors.Join(
		s.signups(ctx), s.memberships(ctx), s.roleChanges(ctx), s.invitations(ctx), s.workspaceSettings(ctx), s.newProjects(ctx),
		s.firstInsights(ctx), s.quietProjects(ctx), s.assistants(ctx), s.subscriptions(ctx), s.payments(ctx), s.freeEvents(ctx), s.firstEvents(ctx),
	)
}

// compare runs a step that tells what is different now from what its last run saw. Nothing says when that changed, only that it was
// after the last run that went through had begun. run gets that time, which is the epoch if none went through yet.
func (s *Service) compare(ctx context.Context, step string, run func(last time.Time) error) error {
	task := "self_analytics." + step + "." + s.projectID // named as cron.State names the job's
	look, err := s.reads.GetSelfAnalyticsLook(ctx, task)
	if err != nil {
		return failed(ctx, "read when pug last looked at the "+step, err)
	}
	if err := run(look.LastStartTime.Time); err != nil {
		return err
	}
	if err := s.writes.MarkCronRun(ctx, dbwrite.MarkCronRunParams{Task: task, LastRunAt: look.StartTime}); err != nil {
		return failed(ctx, "save when pug looked at the "+step, err)
	}
	return nil
}

// failed wraps a step's error, then logs and records it.
func failed(ctx context.Context, op string, err error, attrs ...any) error {
	err = fmt.Errorf("self analytics: %s: %w", op, err)
	slog.ErrorContext(ctx, "self analytics step failed", append(attrs, slogx.Error(err))...)
	telemetry.RecordError(ctx, err)
	return err
}
