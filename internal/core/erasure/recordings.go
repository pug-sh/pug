package erasure

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// recordingsDone stands in done_tables for a person's session replay recordings, files and rows.
const recordingsDone = "recordings"

// errNoRecordingStore keeps a request open: without its person's recording rows, nothing would
// lead to the files.
var errNoRecordingStore = errors.New("a person to erase has session recordings, and no file storage is configured to delete them from")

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
// its sessions left and no such delete unfinished. A chunk saved since the freeze is `pug cron
// recordings`' to erase.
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
		"WHERE database = currentDatabase() AND is_done = 0 AND position(command, ?) > 0", recordings.EraseMarker).Scan(&unfinished); err != nil {
		return fail("failed to read the unfinished deletes of recordings", err)
	}
	if unfinished > 0 {
		return nil
	}
	recorded, err := s.recordedSessions(ctx, reqs)
	if err != nil {
		return fail("failed to read the recordings of erase requests", err)
	}
	left := map[recordings.Session]bool{}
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
	files, err := recordings.EraseSessions(ctx, s.ch, s.recordings, sessions)
	if err != nil {
		return fail("failed to erase the recordings of erase requests", err)
	}
	if files == 0 {
		slog.WarnContext(ctx, "erasure found recordings but none of their files", slog.Int("sessions", len(sessions)))
	}
	return nil
}

// recordedSessions reads the sessions each identifier of reqs recorded in, from the rows the
// table holds. A session's day comes as text: the driver reads a Date as midnight in the server's
// zone, which can be another day in UTC.
func (s *Service) recordedSessions(ctx context.Context, reqs []*batchedRequest) (map[pair][]recordings.Session, error) {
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
	out := map[pair][]recordings.Session{}
	for _, run := range runs {
		q, args := read(run)
		if err := s.scan(clickhouse.Context(ctx, rowsThere), q, args, func(rows interface{ Scan(...any) error }) error {
			var p pair
			var id, day string
			if err := rows.Scan(&p.project, &p.id, &id, &day); err != nil {
				return err
			}
			d, err := time.Parse(time.DateOnly, day)
			if err != nil {
				return err
			}
			out[p] = append(out[p], recordings.Session{ProjectID: p.project, ID: id, Day: d})
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
