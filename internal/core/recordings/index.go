package recordings

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/clickhouse"
)

// ChunkRow is one recording_chunks row: one uploaded chunk's metadata, and where its
// bytes are: Bytes of them in Object, from ObjectOffset.
type ChunkRow struct {
	ProjectID        string
	OrgID            string
	SessionDay       time.Time
	SessionID        string
	StreamID         string
	Seq              uint32
	DistinctID       string
	SessionStartedAt time.Time
	StreamStartedAt  time.Time
	FirstEventAt     time.Time
	LastEventAt      time.Time
	PageURL          string
	Platform         string
	Trigger          string
	RageClicks       uint32
	DeadClicks       uint32
	Bytes            uint32
	Object           string
	ObjectOffset     uint64
	Counted          uint8
	Bot              uint8
	SDKVersion       string
	ReceivedAt       time.Time
}

// SessionSummary is one recorded session, from recording_sessions.
type SessionSummary struct {
	SessionID  string
	DistinctID string
	Day        time.Time
	FirstAt    time.Time
	LastAt     time.Time
	Streams    int32
	Pages      int32
	FirstPage  string
	RageClicks int32
	DeadClicks int32
	Platform   string
	Trigger    string
	Counted    bool
	Bot        bool
}

const chunkInsert = `INSERT INTO recording_chunks (
	project_id, org_id, session_day, session_id, stream_id, seq, distinct_id,
	session_started_at, stream_started_at, first_event_at, last_event_at,
	page_url, platform, trigger, rage_clicks, dead_clicks, bytes, object, object_offset, counted, bot,
	sdk_version, received_at)`

// InsertChunks writes rows to recording_chunks in one insert.
func InsertChunks(ctx context.Context, ch driver.Conn, rows []ChunkRow) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := ch.PrepareBatch(ctx, chunkInsert)
	if err != nil {
		return fmt.Errorf("recordings: prepare chunk insert: %w", err)
	}
	defer clickhouse.AbortUnsent(ctx, batch)
	for _, r := range rows {
		if err := batch.Append(
			r.ProjectID, r.OrgID, r.SessionDay, r.SessionID, r.StreamID, r.Seq, r.DistinctID,
			r.SessionStartedAt, r.StreamStartedAt, r.FirstEventAt, r.LastEventAt,
			r.PageURL, r.Platform, r.Trigger, r.RageClicks, r.DeadClicks, r.Bytes, r.Object, r.ObjectOffset, r.Counted, r.Bot,
			r.SDKVersion, r.ReceivedAt,
		); err != nil {
			return fmt.Errorf("recordings: append chunk %s/%s/%d: %w", r.SessionID, r.StreamID, r.Seq, err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("recordings: send chunk insert: %w", err)
	}
	return nil
}

func query(ctx context.Context, ch driver.Conn, q *chq.Query) (driver.Rows, error) {
	sql, args, err := q.Build()
	if err != nil {
		return nil, err
	}
	return ch.Query(ctx, sql, args...)
}

func queryRow(ctx context.Context, ch driver.Conn, q *chq.Query, dest ...any) error {
	sql, args, err := q.Build()
	if err != nil {
		return err
	}
	return ch.QueryRow(ctx, sql, args...).Scan(dest...)
}

// sessionSummaries selects a project's recorded sessions, in the column order
// scanSessionSummary reads. Callers narrow it.
func sessionSummaries(projectID string) *chq.Query {
	return chq.NewQuery().
		Select(
			"toString(session_id)",
			"any(distinct_id)",
			"session_day",
			"min(first_at)",
			"max(last_at)",
			"toInt32(uniqExactMerge(streams))",
			"toInt32(length(groupUniqArrayIfMerge(50)(pages)))",
			"argMinIfMerge(first_page)",
			"toInt32(arraySum(maxMapMerge(rage).2))",
			"toInt32(arraySum(maxMapMerge(dead).2))",
			"any(platform)",
			"any(trigger)",
			"max(counted)",
			"max(bot)",
		).
		From("recording_sessions").
		Where(chq.Eq("project_id", projectID)).
		GroupBy("session_id", "session_day")
}

func scanSessionSummary(rows driver.Rows) (SessionSummary, error) {
	var (
		s            SessionSummary
		counted, bot uint8
	)
	err := rows.Scan(&s.SessionID, &s.DistinctID, &s.Day, &s.FirstAt, &s.LastAt, &s.Streams, &s.Pages,
		&s.FirstPage, &s.RageClicks, &s.DeadClicks, &s.Platform, &s.Trigger, &counted, &bot)
	s.Counted, s.Bot = counted == 1, bot == 1
	return s, err
}

// ReadSessionSummary reads one session's summary. ok is false when the session has
// no recording.
func ReadSessionSummary(ctx context.Context, ch driver.Conn, projectID, sessionID string) (SessionSummary, bool, error) {
	rows, err := query(ctx, ch, sessionSummaries(projectID).Where(chq.Eq("session_id", sessionID)))
	if err != nil {
		return SessionSummary{}, false, fmt.Errorf("recordings: read session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return SessionSummary{}, false, rows.Err()
	}
	s, err := scanSessionSummary(rows)
	if err != nil {
		return SessionSummary{}, false, fmt.Errorf("recordings: scan session %s: %w", sessionID, err)
	}
	if rows.Next() {
		return SessionSummary{}, false, errors.New("recordings: a session has rows on two days")
	}
	return s, true, rows.Err()
}

// countReadTimeout ends a read an upload waits on. The upload outlives its request, and the
// driver alone waits minutes.
const countReadTimeout = 10 * time.Second

// sessionCounted is whether any chunk of the session was stored counted: what
// Count falls back on when Redis has lost the session's counted mark. The session's
// start picks the one day to look in.
func sessionCounted(ctx context.Context, ch driver.Conn, projectID, sessionID string, start time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, countReadTimeout)
	defer cancel()
	q := chq.NewQuery().
		Select("max(counted)").
		From("recording_chunks").
		Where(chq.Eq("project_id", projectID), chq.Eq("session_id", sessionID),
			chq.RawCond("session_day = toDate(?)", start.UTC()))
	var counted uint8
	if err := queryRow(ctx, ch, q, &counted); err != nil {
		return false, fmt.Errorf("recordings: read whether session %s counted: %w", sessionID, err)
	}
	return counted == 1, nil
}

// startedIn matches the sessions whose day is in [from, to). It compares days: Gte
// would bind from to the millisecond, and drop its day unless from is midnight.
func startedIn(from, to time.Time) chq.Condition {
	return chq.And(
		chq.RawCond("session_day >= toDate(?)", from.UTC()),
		chq.RawCond("session_day < toDate(?)", to.UTC()),
	)
}

// ReadCountedSessions counts the sessions counted in [from, to), by the day each
// session started: the project's, and its whole org's. It rebuilds a period counter
// Redis lost.
func ReadCountedSessions(ctx context.Context, ch driver.Conn, projectID, orgID string, from, to time.Time) (project, org int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, countReadTimeout)
	defer cancel()
	q := chq.NewQuery().
		SelectExpr("uniqExactIf(session_id, project_id = ?)", projectID).
		Select("uniqExact(project_id, session_id)").
		From("recording_chunks"). // puglint:exempt (the org's count spans its projects)
		Where(chq.Eq("org_id", orgID), chq.Eq("counted", 1), startedIn(from, to))
	var p, o uint64
	if err := queryRow(ctx, ch, q, &p, &o); err != nil {
		return 0, 0, fmt.Errorf("recordings: count sessions of org %s: %w", orgID, err)
	}
	return int64(p), int64(o), nil
}
