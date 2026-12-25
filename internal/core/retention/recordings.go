package retention

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

var errNoRecordingStore = errors.New("recordings are past 30 days, and no file storage is configured to delete their files from")

// recordingsCutoff is the first session day kept at now: the UTC date of now less
// 30 days.
func recordingsCutoff(now time.Time) time.Time {
	at := now.Add(-recordings.Kept).UTC()
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
}

// DeleteRecordingsBefore drops the recordings tables' partitions for session days
// before cutoff, then deletes the stored objects of every day before it. The rows
// go first: a failed object delete then leaves objects nothing lists, which the
// next pass finds again, rather than listed recordings with no chunks. With a nil
// store it drops nothing and fails if anything is due: files nothing lists would
// then outlive their 30 days without a word.
func DeleteRecordingsBefore(ctx context.Context, ch driver.Conn, store recordings.Store, cutoff time.Time) error {
	before := cutoff.UTC().Format("20060102")
	for _, table := range recordings.SessionTables {
		var ids []string
		if err := ch.QueryRow(ctx, `
			SELECT arraySort(groupUniqArray(partition_id)) FROM system.parts
			WHERE database = currentDatabase() AND table = ? AND active AND partition_id < ?`,
			table, before).Scan(&ids); err != nil {
			return failed(ctx, "list the partitions of "+table, err)
		}
		if store == nil && len(ids) > 0 {
			return failed(ctx, "expire recordings", errNoRecordingStore)
		}
		for _, id := range ids {
			if err := ch.Exec(ctx, "ALTER TABLE "+table+" DROP PARTITION ID ?", id); err != nil {
				return failed(ctx, "drop partition "+id+" of "+table, err)
			}
			slog.InfoContext(ctx, "recordings expired", slog.String("table", table), slog.String("day", id))
		}
	}
	if store == nil {
		return nil
	}
	days, err := store.ListDays(ctx)
	if err != nil {
		return failed(ctx, "list the stored recording days", err)
	}
	for _, day := range days {
		if !day.Before(cutoff) {
			continue
		}
		prefix, err := s3store.DayPrefix(day)
		if err != nil {
			return failed(ctx, "name the recordings of "+day.Format(time.DateOnly), err)
		}
		n, err := store.DeletePrefix(ctx, prefix)
		if err != nil {
			return failed(ctx, "delete the recordings of "+day.Format(time.DateOnly), err)
		}
		slog.InfoContext(ctx, "recording objects expired", slog.String("day", day.Format(time.DateOnly)), slog.Int("objects", n))
	}
	return nil
}

// WithRecordings returns the service expiring recordings from store. Without it, a
// pass fails once a recording is past 30 days.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}
