package recordings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// overdueAfter is how old the oldest recording day may get where no org keeps longer.
	// A daily retention pass keeps it under 32 days: 30 kept, the cutoff rounded down to
	// a day, and the day until the next pass.
	overdueAfter = 32 * 24 * time.Hour
	// passedWithin is how recent the last clean pass must be, for an older day to be there
	// because its org keeps longer. Two days leave room for one that failed.
	passedWithin = 48 * time.Hour
	// waitingTooLong is how long an uploaded chunk may wait to be saved. The job runs
	// every 5 minutes.
	waitingTooLong = time.Hour
)

// RetentionTask is the row in cron_state of the last pass of `pug cron retention` that
// left no recording past its org's length.
const RetentionTask = "retention.recordings"

// Monitoring guidance: alert on any increase. It means recordings outlive the length
// they are kept for, most likely because nothing runs `pug cron retention`.
var retentionOverdueCounter metric.Int64Counter

func init() {
	var err error
	retentionOverdueCounter, err = otel.Meter("github.com/pug-sh/pug/internal/core/recordings").Int64Counter(
		"recordings.retention_overdue_total",
		metric.WithDescription("Hourly checks that found recordings older than 32 days with no recent pass that cleaned up."),
	)
	if err != nil {
		slog.ErrorContext(context.Background(), "failed to register recordings.retention_overdue_total counter", slogx.Error(err))
	}
}

// Watch checks at once, then every hour, that session replay's two jobs keep up, and
// logs when one doesn't: `pug cron retention` leaves no recording past its org's
// length, and `pug cron recordings` no uploaded chunk waiting over an hour. It returns
// when ctx ends.
func Watch(ctx context.Context, store Store, pg *dbread.Queries, js jetstream.JetStream, now func() time.Time) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		watchRetention(ctx, store, pg, now())
		watchWaiting(ctx, js, now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func watchRetention(ctx context.Context, store Store, pg *dbread.Queries, now time.Time) {
	oldest, overdue, err := checkRetention(ctx, store, pg, now)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		slog.ErrorContext(ctx, "failed to check recordings retention", slogx.Error(err))
		telemetry.RecordError(ctx, err)
	case overdue:
		slog.WarnContext(ctx, "recordings older than 32 days: is pug scheduler running, or pug cron retention scheduled, and does it succeed?",
			slog.String("oldest_day", oldest.Format(time.DateOnly)))
		retentionOverdueCounter.Add(ctx, 1)
	}
}

func watchWaiting(ctx context.Context, js jetstream.JetStream, now time.Time) {
	stream, err := js.Stream(ctx, natsdeps.RecordingsStream)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to check the recordings waiting in NATS", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return
	}
	if s := stream.CachedInfo().State; s.Msgs > 0 && now.Sub(s.FirstTime) > waitingTooLong {
		slog.ErrorContext(ctx, "recordings have waited over an hour to be saved: is pug scheduler running, or pug cron recordings scheduled, with this server's PUG_RECORDINGS_S3_* variables, and does it succeed and keep up?",
			slog.Time("oldest", s.FirstTime), slog.Uint64("chunks", s.Msgs))
	}
}

// checkRetention reads the oldest session day with files, and whether it is overdue at
// now. Retention deletes a day's files last, so a pass that failed on them shows too. No
// recordings is never overdue.
func checkRetention(ctx context.Context, store Store, pg *dbread.Queries, now time.Time) (time.Time, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	days, err := store.ListDays(ctx)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("recordings: read the oldest day: %w", err)
	}
	if len(days) == 0 {
		return time.Time{}, false, nil
	}
	if now.Sub(days[0]) <= overdueAfter {
		return days[0], false, nil
	}
	// An org may keep its recordings longer, so an old day alone doesn't tell.
	last, err := pg.GetCronState(ctx, RetentionTask)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, fmt.Errorf("recordings: read the last clean pass: %w", err)
	}
	return days[0], now.Sub(last.LastRunAt.Time) > passedWithin, nil
}
