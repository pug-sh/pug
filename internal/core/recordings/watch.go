package recordings

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// overdueAfter is how old the oldest recording day may get. A daily retention pass
	// keeps it under 32 days: 30 kept, the cutoff rounded down to a day, and the day
	// until the next pass.
	overdueAfter = 32 * 24 * time.Hour
	// waitingTooLong is how long an uploaded chunk may wait to be saved. The job runs
	// every 5 minutes.
	waitingTooLong = time.Hour
)

// Monitoring guidance: alert on any increase. It means recordings outlive the 30
// days replay promises, most likely because nothing runs `pug cron retention`.
var retentionOverdueCounter metric.Int64Counter

func init() {
	var err error
	retentionOverdueCounter, err = otel.Meter("github.com/pug-sh/pug/internal/core/recordings").Int64Counter(
		"recordings.retention_overdue_total",
		metric.WithDescription("Hourly checks that found recordings older than 32 days."),
	)
	if err != nil {
		slog.ErrorContext(context.Background(), "failed to register recordings.retention_overdue_total counter", slogx.Error(err))
	}
}

// Watch checks at once, then every hour, that session replay's two jobs keep up, and
// logs when one doesn't: `pug cron retention` leaves no recording older than 32 days,
// and `pug cron recordings` no uploaded chunk waiting over an hour. It returns when
// ctx ends.
func Watch(ctx context.Context, ch driver.Conn, js jetstream.JetStream, now func() time.Time) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		watchRetention(ctx, ch, now())
		watchWaiting(ctx, js, now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func watchRetention(ctx context.Context, ch driver.Conn, now time.Time) {
	oldest, overdue, err := checkRetention(ctx, ch, now)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		slog.ErrorContext(ctx, "failed to check recordings retention", slogx.Error(err))
		telemetry.RecordError(ctx, err)
	case overdue:
		slog.WarnContext(ctx, "recordings older than 32 days: is pug cron retention scheduled?",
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
		slog.ErrorContext(ctx, "recordings have waited over an hour to be saved: is pug cron recordings scheduled, with this server's PUG_RECORDINGS_S3_* variables, and does it succeed and keep up?",
			slog.Time("oldest", s.FirstTime), slog.Uint64("chunks", s.Msgs))
	}
}

// checkRetention reads the oldest session day with recordings, and whether it is
// overdue at now. No recordings is never overdue.
func checkRetention(ctx context.Context, ch driver.Conn, now time.Time) (time.Time, bool, error) {
	q := chq.NewQuery().
		Select("min(partition_id)").
		From("system.parts").
		Where(chq.RawCond("database = currentDatabase()"), chq.Eq("table", "recording_chunks"), chq.RawCond("active"))
	var oldest string
	if err := queryRow(ctx, ch, q, &oldest); err != nil {
		return time.Time{}, false, fmt.Errorf("recordings: read the oldest day: %w", err)
	}
	if oldest == "" {
		return time.Time{}, false, nil
	}
	day, err := time.Parse("20060102", oldest)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("recordings: oldest partition %q: %w", oldest, err)
	}
	return day, now.Sub(day) > overdueAfter, nil
}
