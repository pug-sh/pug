package recordings

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// overdueAfter is how old the oldest recording day may get. A daily retention pass
// keeps it under 32 days: 30 kept, the cutoff rounded down to a day, and the day
// until the next pass.
const overdueAfter = 32 * 24 * time.Hour

// Monitoring guidance: alert on any increase. It means recordings outlive the 30
// days replay promises, most likely because nothing runs `pug cron retention`.
var retentionOverdueCounter metric.Int64Counter

func init() {
	var err error
	retentionOverdueCounter, err = otel.Meter("github.com/pug-sh/pug/internal/core/recordings").Int64Counter(
		"recordings.retention_overdue_total",
		metric.WithDescription("Daily checks that found recordings older than 32 days."),
	)
	if err != nil {
		slog.ErrorContext(context.Background(), "failed to register recordings.retention_overdue_total counter", slogx.Error(err))
	}
}

// WatchRetention checks at once, then once a day, that no recording is older than
// 32 days, and warns when one is. It returns when ctx ends.
func WatchRetention(ctx context.Context, ch driver.Conn, now func() time.Time) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		oldest, overdue, err := checkRetention(ctx, ch, now())
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.ErrorContext(ctx, "failed to check recordings retention", slogx.Error(err))
			telemetry.RecordError(ctx, err)
		case overdue:
			slog.WarnContext(ctx, "recordings older than 32 days: is pug cron retention scheduled?",
				slog.String("oldest_day", oldest.Format(time.DateOnly)))
			retentionOverdueCounter.Add(ctx, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// checkRetention reads the oldest session day with recordings, and whether it is
// overdue at now. No recordings is never overdue.
func checkRetention(ctx context.Context, ch driver.Conn, now time.Time) (time.Time, bool, error) {
	var oldest string
	if err := ch.QueryRow(ctx, `
		SELECT min(partition_id) FROM system.parts
		WHERE database = currentDatabase() AND table = 'recording_chunks' AND active`).Scan(&oldest); err != nil {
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
