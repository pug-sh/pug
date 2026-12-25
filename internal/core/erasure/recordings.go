package erasure

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// recordingsDone stands in done_tables for a person's session replay recordings, files and rows.
const recordingsDone = "recordings"

// recordingsMarker names the deletes of recording rows in system.mutations, as marker names a
// batch's.
const recordingsMarker = "'erasure:recordings' != ''"

// errNoRecordingStore keeps a request open: without its person's recording rows, nothing would
// lead to the files.
var errNoRecordingStore = errors.New("a person to erase has session recordings, and no file storage is configured to delete them from")

// recordedSession is a session's recording, and the day its files are under.
type recordedSession struct{ project, id, day string }

// WithRecordings returns the service deleting recordings' files from store. Without it, a request
// of someone with recordings stays open.
func (s *Service) WithRecordings(store recordings.Store) *Service {
	c := *s
	c.recordings = store
	return &c
}

// recordingsTimeout bounds a pass's work on recordings, so slow file storage leaves the rest of the
// pass its time.
const recordingsTimeout = time.Minute

// eraseRecordings erases the recordings of reqs: every session one of a person's identifiers
// recorded in, whole, since any chunk of it can show them. The files go first, then the rows, which
// lead a later pass back to whatever this one missed. A request is done once a pass finds none of
// its sessions left and no such delete unfinished. A chunk indexed since the freeze is the index
// worker's to erase.
func (s *Service) eraseRecordings(ctx context.Context, reqs []*batchedRequest) error {
	reqs = slices.DeleteFunc(slices.Clone(reqs), func(r *batchedRequest) bool { return r.done[recordingsDone] })
	if len(reqs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, recordingsTimeout)
	defer cancel()
	fail := func(msg string, err error) error {
		slog.ErrorContext(ctx, msg, slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	var unfinished uint64
	if err := s.ch.QueryRow(ctx, "SELECT count() FROM system.mutations "+
		"WHERE database = currentDatabase() AND is_done = 0 AND position(command, ?) > 0", recordingsMarker).Scan(&unfinished); err != nil {
		return fail("failed to read the unfinished deletes of recordings", err)
	}
	if unfinished > 0 {
		return nil
	}
	recorded, err := s.recordedSessions(ctx, reqs)
	if err != nil {
		return fail("failed to read the recordings of erase requests", err)
	}
	left := map[recordedSession]bool{}
	for _, r := range reqs {
		done := true
		for _, id := range r.ids {
			for _, rs := range recorded[pair{r.projectID, id}] {
				left[rs], done = true, false
			}
		}
		if done {
			r.done[recordingsDone] = true
		}
	}
	if len(left) == 0 {
		return nil
	}
	if s.recordings == nil {
		return fail("erasure left recordings in place", errNoRecordingStore)
	}
	sessions := slices.Collect(maps.Keys(left))
	files, err := s.deleteFiles(ctx, sessions)
	if err != nil {
		return fail("failed to delete the recording files of erase requests", err)
	}
	if files == 0 {
		slog.WarnContext(ctx, "erasure found recordings but none of their files", slog.Int("sessions", len(sessions)))
	}
	for _, t := range recordings.SessionTables {
		for run := range slices.Chunk(sessions, s.lim.tuples) {
			q, args := deleteSessions(t, run)
			if err := s.ch.Exec(ctx, q, args...); err != nil {
				return fail("failed to queue a delete of recording rows", err)
			}
		}
	}
	return nil
}

// recordedSessions reads the sessions each identifier of reqs recorded in, from the rows the
// table holds. A session's day comes as text: the driver reads a Date as midnight in the server's
// zone, which can be another day in UTC.
func (s *Service) recordedSessions(ctx context.Context, reqs []*batchedRequest) (map[pair][]recordedSession, error) {
	var pairs []pair
	for _, r := range reqs {
		for _, id := range r.ids {
			pairs = append(pairs, pair{r.projectID, id})
		}
	}
	read := func(ps []pair) (string, []any) {
		w, args := where(table{key: "distinct_id"}, ps)
		return "SELECT DISTINCT project_id, distinct_id, toString(session_id), toString(session_day) FROM recording_chunks WHERE " + w, args
	}
	// An identifier too long to read is longer than any an upload takes, so it recorded nothing.
	runs, _ := chunks(pairs, emptyQueryLen(read), s.lim)
	out := map[pair][]recordedSession{}
	for _, run := range runs {
		q, args := read(run)
		if err := s.scan(clickhouse.Context(ctx, rowsThere), q, args, func(rows interface{ Scan(...any) error }) error {
			var p pair
			var rs recordedSession
			if err := rows.Scan(&p.project, &p.id, &rs.id, &rs.day); err != nil {
				return err
			}
			rs.project = p.project
			out[p] = append(out[p], rs)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// deleteFiles deletes the files of sessions, and returns how many it deleted.
func (s *Service) deleteFiles(ctx context.Context, sessions []recordedSession) (int64, error) {
	var files atomic.Int64
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for _, rs := range sessions {
		g.Go(func() error {
			day, err := time.Parse(time.DateOnly, rs.day)
			if err != nil {
				return err
			}
			folder, err := s3store.SessionPrefix(day, rs.project, rs.id)
			if err != nil {
				return err
			}
			n, err := s.recordings.DeletePrefix(ctx, folder)
			files.Add(int64(n))
			return err
		})
	}
	err := g.Wait()
	return files.Load(), err
}

// deleteSessions queues the deletion of sessions' rows on one of the recording tables.
func deleteSessions(table string, sessions []recordedSession) (string, []any) {
	args := make([]any, 0, 2*len(sessions))
	for _, rs := range sessions {
		args = append(args, rs.project, rs.id)
	}
	return "ALTER TABLE " + table + " DELETE WHERE (project_id, session_id) IN (" +
		placeholders(len(sessions), "(?, toUUID(?))") + ") AND " + recordingsMarker + " SETTINGS mutations_sync = 0", args
}
