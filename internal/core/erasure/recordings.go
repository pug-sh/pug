package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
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
// recorded in, whole, since any chunk of it can show them. The files go first, then the sessions'
// summaries. The chunks' rows wait until a later pass finds the summaries gone: only those rows
// name every person in a session, so they lead back to whatever is left of it. A request is done
// once a pass finds none of its sessions left. A chunk saved since the freeze is `pug cron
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
	// Read before the rows, so a delete that finishes in between isn't queued again.
	q, args, err := chq.NewQuery().
		Select("count()", "argMax(table, latest_fail_reason)", "max(latest_fail_reason)").
		From("system.mutations").
		Where(
			chq.RawCond("database = currentDatabase()"),
			chq.Eq("is_done", 0),
			chq.RawCond("position(command, ?) > 0", recordings.EraseMarker),
		).
		Build()
	if err != nil {
		return fail("failed to build the query of unfinished deletes of recordings", err)
	}
	var unfinished uint64
	var failing, reason string
	if err := s.ch.QueryRow(ctx, q, args...).Scan(&unfinished, &failing, &reason); err != nil {
		return fail("failed to read the unfinished deletes of recordings", err)
	}
	recorded, err := s.recordedSessions(ctx, reqs)
	if err != nil {
		return fail("failed to read the recordings of erase requests", err)
	}
	left := map[recordings.Session]bool{}
	takes := map[*batchedRequest][]string{}
	for _, r := range reqs {
		for _, id := range r.ids {
			for _, rs := range recorded[pair{r.projectID, id}] {
				left[rs] = true
				takes[r] = append(takes[r], rs.ID)
			}
		}
		if len(takes[r]) == 0 {
			r.done[recordingsDone] = true
		}
	}
	if len(left) == 0 {
		return nil
	}
	if reason != "" {
		return fail("erasure left recordings in place", fmt.Errorf("an unfinished mutation on %s is failing: %s", failing, reason))
	}
	if unfinished > 0 {
		return nil
	}
	if s.recordings == nil {
		return fail("erasure left recordings in place", errNoRecordingStore)
	}
	summarized, err := s.summarized(ctx, left)
	if err != nil {
		return fail("failed to read the summaries of erase requests' recordings", err)
	}
	var withSummary, without []recordings.Session
	for rs := range left {
		if summarized[pair{rs.ProjectID, rs.ID}] {
			withSummary = append(withSummary, rs)
		} else {
			without = append(without, rs)
		}
	}
	for r, sessions := range takes {
		if err := s.write.AddErasedSessions(ctx, dbwrite.AddErasedSessionsParams{
			SessionIds: sessions, ID: r.id, ProjectID: r.projectID,
		}); err != nil {
			return fail("failed to record the sessions erase requests take", err)
		}
	}
	files, err := recordings.EraseSummaries(ctx, s.ch, s.recordings, withSummary)
	if err != nil {
		return fail("failed to erase the recordings of erase requests", err)
	}
	if files == 0 && len(withSummary) > 0 {
		slog.WarnContext(ctx, "erasure found recordings but none of their files", slog.Int("sessions", len(withSummary)))
	}
	if _, err := recordings.EraseSessions(ctx, s.ch, s.recordings, without); err != nil {
		return fail("failed to erase the recordings of erase requests", err)
	}
	return nil
}

// recordedSessions reads the sessions each identifier of reqs recorded in, from either table. A
// session's day comes as text: the driver reads a Date as midnight in the server's zone, which can
// be another day in UTC.
func (s *Service) recordedSessions(ctx context.Context, reqs []*batchedRequest) (map[pair][]recordings.Session, error) {
	var pairs []pair
	for _, r := range reqs {
		for _, id := range r.ids {
			pairs = append(pairs, pair{r.projectID, id})
		}
	}
	out := map[pair][]recordings.Session{}
	columns := []string{"DISTINCT project_id", "distinct_id", "toString(session_id)", "toString(session_day)"}
	for _, tb := range recordings.SessionTables {
		if err := s.recordingRows(ctx, tb, columns, "distinct_id", pairs, func(rows interface{ Scan(...any) error }) error {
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

// summarized reads which of sessions have a summary, on whatever day: a delete takes a session's
// rows of every day.
func (s *Service) summarized(ctx context.Context, sessions map[recordings.Session]bool) (map[pair]bool, error) {
	pairs := make([]pair, 0, len(sessions))
	for rs := range sessions {
		pairs = append(pairs, pair{rs.ProjectID, rs.ID})
	}
	out := map[pair]bool{}
	err := s.recordingRows(ctx, "recording_sessions", []string{"DISTINCT project_id", "toString(session_id)"}, "session_id", pairs,
		func(rows interface{ Scan(...any) error }) error {
			var p pair
			if err := rows.Scan(&p.project, &p.id); err != nil {
				return err
			}
			out[p] = true
			return nil
		})
	return out, err
}

// recordingRows reads columns of tb's rows for pairs by key, of the rows the table holds, and
// hands each to row.
func (s *Service) recordingRows(ctx context.Context, tb string, columns []string, key string, pairs []pair, row func(interface{ Scan(...any) error }) error) error {
	read := func(ps []pair) (string, []any, error) {
		w, args := where(table{key: key}, ps)
		return chq.NewQuery().
			Select(columns...).
			From(tb). // puglint:exempt (where names the project of each pair)
			Where(chq.RawCond(w, args...)).
			Build()
	}
	q, args, err := read(nil)
	if err != nil {
		return err
	}
	// An identifier too long to read is longer than any an upload takes, so it recorded nothing.
	runs, _ := chunks(pairs, renderedLen(q, args), s.lim)
	for _, run := range runs {
		if q, args, err = read(run); err != nil {
			return err
		}
		if err := s.scan(clickhouse.Context(ctx, rowsThere), q, args, row); err != nil {
			return err
		}
	}
	return nil
}
