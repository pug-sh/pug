package retention

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/slogx"
)

var errNoRecordingStore = errors.New("recordings are past their length, and no file storage is configured to delete their files from")

const (
	// recordingsTimeout bounds a pass's work on recordings, so slow file storage leaves
	// the orgs' event history most of the pass's time.
	recordingsTimeout = 10 * time.Minute
	foldersAtOnce     = 16
	partitionDay      = "20060102"
)

// recordingsCutoff is the first session day that a length of days keeps at now: the
// UTC date that many days before. The zero time keeps every day.
func recordingsCutoff(now time.Time, days int64) time.Time {
	now = now.UTC()
	// AddDate wraps a length near MaxInt64 to a date in the future.
	if days > int64(now.Sub(time.Unix(0, 0))/(24*time.Hour)) {
		return time.Time{}
	}
	y, m, d := now.AddDate(0, 0, -int(days)).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

type expiry struct {
	// cutoff is the first session day that every project keeps.
	cutoff time.Time
	// longer is the first session day kept by each project that keeps more than that.
	longer map[string]time.Time
}

// recordingsExpiry is what a pass at now deletes, by the length of each org's
// recordings. An org with none has failed, and its projects keep all they have. A
// project that pug doesn't know gets the length every org does.
func (s *Service) recordingsExpiry(ctx context.Context, orgs []string, lengths map[string]int64, now time.Time) (expiry, error) {
	e := expiry{cutoff: recordingsCutoff(now, entitlement.DefaultRecordingsDays), longer: map[string]time.Time{}}
	keepsLonger := func(orgID string) bool {
		days, ok := lengths[orgID]
		return !ok || days > entitlement.DefaultRecordingsDays
	}
	if !slices.ContainsFunc(orgs, keepsLonger) {
		return e, nil
	}
	live, err := s.read.ListLiveProjects(ctx)
	if err != nil {
		return expiry{}, failed(ctx, "list live projects", err)
	}
	for _, p := range live {
		if !keepsLonger(p.OrgID) {
			continue
		}
		var from time.Time
		if days, ok := lengths[p.OrgID]; ok {
			from = recordingsCutoff(now, days)
		}
		e.longer[p.ID] = from
	}
	return e, nil
}

func (e expiry) due(projects []string, day time.Time) []string {
	var due []string
	for _, id := range projects {
		from, ok := e.longer[id]
		if !ok {
			from = e.cutoff
		}
		if day.Before(from) {
			due = append(due, id)
		}
	}
	return due
}

// keeps is whether any project keeps its recordings of day. It goes by the lengths alone: a
// recording can be saved weeks late, after a pass listed the projects that have some.
func (e expiry) keeps(day time.Time) bool {
	for _, from := range e.longer {
		if !day.Before(from) {
			return true
		}
	}
	return false
}

// expireRecordings deletes rows before files: a failed file delete then leaves files
// nothing lists, which the next pass finds again. With no file storage it fails if
// anything is due, since the files would otherwise stay without a word.
func (s *Service) expireRecordings(ctx context.Context, e expiry) error {
	ctx, cancel := context.WithTimeout(ctx, recordingsTimeout)
	defer cancel()
	// The days whose rows stayed, by partition: their files stay too, since the rows still list them.
	stayed := map[string]error{}
	for _, table := range recordings.SessionTables {
		if err := s.expireRecordingRows(ctx, table, e, stayed); err != nil {
			return err
		}
	}
	errs := slices.Collect(maps.Values(stayed))
	if s.recordings != nil {
		errs = append(errs, s.expireRecordingFiles(ctx, e, stayed))
	}
	return errors.Join(errs...)
}

// expireRecordingRows goes on past a day whose rows stay, and adds it to stayed. A day already
// there keeps its rows in the next table as well.
func (s *Service) expireRecordingRows(ctx context.Context, table string, e expiry, stayed map[string]error) error {
	days, err := s.recordedProjects(ctx, table, e.cutoff)
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(days)) {
		if err := ctx.Err(); err != nil {
			return failed(ctx, "cut short deleting rows of "+table, err)
		}
		day, err := time.Parse(partitionDay, id)
		if err != nil {
			return failed(ctx, "read the day of partition "+id+" of "+table, err)
		}
		due := e.due(days[id], day)
		switch {
		case len(due) == 0 || stayed[id] != nil:
			continue
		case s.recordings == nil:
			return failed(ctx, "expire recordings", errNoRecordingStore)
		case !e.keeps(day):
			if err := s.ch.Exec(ctx, "ALTER TABLE "+table+" DROP PARTITION ID ?", id); err != nil {
				stayed[id] = failed(ctx, "drop partition "+id+" of "+table, err)
				continue
			}
		default:
			if err := s.deleteFromPartition(ctx, table, id, due); err != nil {
				stayed[id] = err
				continue
			}
		}
		slog.InfoContext(ctx, "recordings expired", slog.String("table", table), slog.String("day", id),
			slog.Int("projects", len(due)), slog.Int("projects_kept", len(days[id])-len(due)))
	}
	return nil
}

// deleteFromPartition waits for the delete, since the files go next.
func (s *Service) deleteFromPartition(ctx context.Context, table, id string, projects []string) error {
	for ids := range slices.Chunk(projects, maxProjects) {
		in := chq.In("project_id", ids)
		query := "ALTER TABLE " + table + " DELETE IN PARTITION ID ? WHERE " + in.SQL() + " SETTINGS mutations_sync = 1"
		if err := s.ch.Exec(ctx, query, append([]any{id}, in.Args()...)...); err != nil {
			return failed(ctx, "delete from partition "+id+" of "+table, err)
		}
	}
	return nil
}

// recordedProjects maps each partition of table for a day before cutoff to the projects
// with rows in it.
func (s *Service) recordedProjects(ctx context.Context, table string, cutoff time.Time) (map[string][]string, error) {
	query, args, err := chq.NewQuery().
		Select("_partition_id", "groupUniqArray(project_id)").
		From(table). // puglint:exempt (the days of every project are due)
		Where(chq.Lt("_partition_id", cutoff.Format(partitionDay))).
		GroupBy("_partition_id").
		Build()
	if err != nil {
		return nil, failed(ctx, "build the query of "+table+"'s days", err)
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, failed(ctx, "list the days of "+table, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close the days of a recordings table", slogx.Error(err))
		}
	}()
	out := map[string][]string{}
	for rows.Next() {
		var id string
		var projects []string
		if err := rows.Scan(&id, &projects); err != nil {
			return nil, failed(ctx, "scan the days of "+table, err)
		}
		out[id] = projects
	}
	if err := rows.Err(); err != nil {
		return nil, failed(ctx, "list the days of "+table, err)
	}
	return out, nil
}

// expireRecordingFiles goes on past a day whose files stay, and returns every failure.
func (s *Service) expireRecordingFiles(ctx context.Context, e expiry, stayed map[string]error) error {
	days, err := s.recordings.ListDays(ctx)
	if err != nil {
		return failed(ctx, "list the stored recording days", err)
	}
	var errs []error
	for _, day := range days {
		if !day.Before(e.cutoff) || stayed[day.Format(partitionDay)] != nil {
			continue
		}
		// Else a pass past its time reports every day left as a failed delete.
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, failed(ctx, "cut short deleting recordings", err))...)
		}
		n, err := s.expireRecordingDay(ctx, e, day)
		if err != nil {
			errs = append(errs, failed(ctx, "delete the recordings of "+day.Format(time.DateOnly), err))
		}
		if n > 0 {
			slog.InfoContext(ctx, "recording objects expired", slog.String("day", day.Format(time.DateOnly)), slog.Int("objects", n))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) expireRecordingDay(ctx context.Context, e expiry, day time.Time) (int, error) {
	if !e.keeps(day) {
		folder, err := s3store.DayPrefix(day)
		if err != nil {
			return 0, err
		}
		return s.recordings.DeletePrefix(ctx, folder)
	}
	projects, err := s.recordings.ListProjects(ctx, day)
	if err != nil {
		return 0, err
	}

	var deleted atomic.Int64
	// No context of its own, which would stop the others at the first failure.
	var g errgroup.Group
	g.SetLimit(foldersAtOnce)
	for _, project := range e.due(projects, day) {
		g.Go(func() error {
			folder, err := s3store.ProjectDayPrefix(day, project)
			if err != nil {
				return err
			}
			n, err := s.recordings.DeletePrefix(ctx, folder)
			deleted.Add(int64(n))
			return err
		})
	}
	err = g.Wait()
	return int(deleted.Load()), err
}

// WithRecordings returns the service expiring recordings from store. Without it, a
// pass fails once a recording is past its length.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}
