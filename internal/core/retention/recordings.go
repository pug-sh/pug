package retention

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

// recordingTables are session replay's ClickHouse tables, partitioned by the day a
// session started (toYYYYMMDD(session_day)).
var recordingTables = []string{"recording_chunks", "recording_sessions"}

// recordingsKept is how long recordings are kept, on every deployment.
const recordingsKept = 30 * 24 * time.Hour

// recordingsCutoff is the first session day kept at now: the UTC date of now less
// 30 days.
func recordingsCutoff(now time.Time) time.Time {
	at := now.Add(-recordingsKept).UTC()
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
}

// partitionID is a recordings table's partition id: a day as yyyymmdd. It goes
// into an ALTER statement, which takes no bound parameters.
var partitionID = regexp.MustCompile(`^[0-9]{8}$`)

// DeleteRecordingsBefore drops the recordings tables' partitions for session days
// before cutoff, then deletes the stored objects of every day before it. The index
// goes first: a failed object delete then leaves objects nothing lists, which the
// next pass finds again, rather than listed recordings with no chunks. A nil store
// skips the objects.
func DeleteRecordingsBefore(ctx context.Context, ch driver.Conn, store recordings.Store, cutoff time.Time) error {
	before := cutoff.UTC().Format("20060102")
	for _, table := range recordingTables {
		var ids []string
		if err := ch.QueryRow(ctx, `
			SELECT arraySort(groupUniqArray(partition_id)) FROM system.parts
			WHERE database = currentDatabase() AND table = ? AND active AND partition_id < ?`,
			table, before).Scan(&ids); err != nil {
			return failed(ctx, "list the partitions of "+table, err)
		}
		for _, id := range ids {
			if !partitionID.MatchString(id) {
				return failed(ctx, "drop a partition of "+table, fmt.Errorf("unexpected partition id %q", id))
			}
			if err := ch.Exec(ctx, "ALTER TABLE "+table+" DROP PARTITION ID '"+id+"'"); err != nil {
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

// WithRecordings returns the service deleting expired recordings' objects from
// store too. Without it, a pass expires only their index.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}
