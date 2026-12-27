package retention

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

var errNoRecordingStore = errors.New("recordings are past 30 days, and no file storage is configured to delete their files from")

// recordingsTimeout bounds a pass's work on recordings, so slow file storage leaves the orgs' event
// history most of the pass's time.
const recordingsTimeout = 10 * time.Minute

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
	ctx, cancel := context.WithTimeout(ctx, recordingsTimeout)
	defer cancel()
	before := cutoff.UTC().Format("20060102")
	for _, table := range recordings.SessionTables {
		query, args, err := chq.NewQuery().
			Select("arraySort(groupUniqArray(partition_id))").
			From("system.parts").
			Where(
				chq.RawCond("database = currentDatabase()"),
				chq.Eq("table", table),
				chq.RawCond("active"),
				chq.Lt("partition_id", before),
			).
			Build()
		if err != nil {
			return failed(ctx, "build the query of "+table+"'s partitions", err)
		}
		var ids []string
		if err := ch.QueryRow(ctx, query, args...).Scan(&ids); err != nil {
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
	var errs []error
	for _, day := range days {
		if !day.Before(cutoff) {
			continue
		}
		// Else a pass past its time reports every day left as a failed delete.
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, failed(ctx, "cut short deleting recordings", err))...)
		}
		prefix, err := s3store.DayPrefix(day)
		if err != nil {
			errs = append(errs, failed(ctx, "name the recordings of "+day.Format(time.DateOnly), err))
			continue
		}
		n, err := store.DeletePrefix(ctx, prefix)
		if err != nil {
			errs = append(errs, failed(ctx, "delete the recordings of "+day.Format(time.DateOnly), err))
			continue
		}
		slog.InfoContext(ctx, "recording objects expired", slog.String("day", day.Format(time.DateOnly)), slog.Int("objects", n))
	}
	return errors.Join(errs...)
}

// WithRecordings returns the service expiring recordings from store. Without it, a
// pass fails once a recording is past 30 days.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}
