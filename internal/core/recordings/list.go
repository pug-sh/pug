package recordings

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// Filter narrows ListRecordings. Zero values filter nothing.
type Filter struct {
	RageClicks, DeadClicks bool
	MinDuration            time.Duration
	// PageContains matches any page of the session, ignoring case.
	PageContains string
	// DistinctID matches any chunk of the session.
	DistinctID string
	// From and To bound the session's first recorded moment, [From, To).
	From, To    time.Time
	IncludeBots bool
}

// Cursor is the last session of a ListRecordings page, which the next page starts after.
type Cursor struct {
	FirstAt   time.Time
	SessionID string
}

type cursorWire struct {
	FirstAt   *int64 `json:"t"`
	SessionID string `json:"i"`
}

// Encode returns c as an opaque page token: base64url JSON.
func (c Cursor) Encode() string {
	ms := c.FirstAt.UnixMilli()
	b, _ := json.Marshal(cursorWire{FirstAt: &ms, SessionID: c.SessionID}) // two plain fields never fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads a page token Encode wrote.
func DecodeCursor(token string) (*Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}
	var w cursorWire
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}
	if w.FirstAt == nil {
		return nil, errors.New("invalid page token: no time")
	}
	if _, err := uuid.Parse(w.SessionID); err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}
	return &Cursor{FirstAt: time.UnixMilli(*w.FirstAt).UTC(), SessionID: w.SessionID}, nil
}

// ListRecordings reads the project's counted sessions newest first, by their first
// recorded moment, pageSize at a time. The cursor it returns is nil on the last page.
func ListRecordings(ctx context.Context, ch driver.Conn, projectID string, f Filter, pageSize int, after *Cursor) ([]SessionSummary, *Cursor, error) {
	where, args := []string{"project_id = ?"}, []any{projectID}
	if f.DistinctID != "" {
		// distinct_id is any() of the session's chunks: one identify mid-session gives
		// it two, so match the chunks.
		where = append(where, "session_id IN (SELECT session_id FROM recording_chunks WHERE project_id = ? AND distinct_id = ?)")
		args = append(args, projectID, f.DistinctID)
	}
	having := []string{"max(counted) = 1"}
	if !f.IncludeBots {
		having = append(having, "max(bot) = 0")
	}
	if f.RageClicks {
		having = append(having, "arraySum(maxMapMerge(rage).2) > 0")
	}
	if f.DeadClicks {
		having = append(having, "arraySum(maxMapMerge(dead).2) > 0")
	}
	if f.MinDuration > 0 {
		having = append(having, "dateDiff('millisecond', min(first_at), max(last_at)) >= ?")
		args = append(args, f.MinDuration.Milliseconds())
	}
	if f.PageContains != "" {
		having = append(having, "arrayExists(p -> positionCaseInsensitiveUTF8(p, ?) > 0, groupUniqArrayIfMerge(50)(pages))")
		args = append(args, f.PageContains)
	}
	if !f.From.IsZero() {
		having = append(having, "toUnixTimestamp64Milli(min(first_at)) >= ?")
		args = append(args, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		having = append(having, "toUnixTimestamp64Milli(min(first_at)) < ?")
		args = append(args, f.To.UnixMilli())
	}
	if after != nil {
		having = append(having, "(toUnixTimestamp64Milli(min(first_at)), session_id) < (?, toUUID(?))")
		args = append(args, after.FirstAt.UnixMilli(), after.SessionID)
	}
	args = append(args, pageSize+1)

	rows, err := ch.Query(ctx, sessionSummarySelect+`
		WHERE `+strings.Join(where, " AND ")+`
		GROUP BY session_id, session_day
		HAVING `+strings.Join(having, " AND ")+`
		ORDER BY min(first_at) DESC, session_id DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("recordings: list sessions of project %s: %w", projectID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionSummary
	for rows.Next() {
		s, err := scanSessionSummary(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("recordings: scan session: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("recordings: list sessions of project %s: %w", projectID, err)
	}
	if len(out) <= pageSize {
		return out, nil, nil
	}
	out = out[:pageSize]
	last := out[len(out)-1]
	return out, &Cursor{FirstAt: last.FirstAt, SessionID: last.SessionID}, nil
}

// Stream is one page load in one tab: one recorder's run.
type Stream struct {
	StreamID           string
	StartedAt, EndedAt time.Time
	PageURL            string
	ChunkCount, MaxSeq uint32
	Bytes              int64
}

// ReadStreams reads a session's streams, oldest first, and whether it counted.
func ReadStreams(ctx context.Context, ch driver.Conn, projectID, sessionID string) ([]Stream, bool, error) {
	rows, err := ch.Query(ctx, `
		SELECT toString(stream_id), min(first_event_at), max(last_event_at),
			argMinIf(page_url, seq, page_url != ''), toUInt32(count()), max(seq),
			toInt64(sum(bytes)), max(counted)
		FROM recording_chunks FINAL
		WHERE project_id = ? AND session_id = toUUID(?)
		GROUP BY stream_id
		ORDER BY min(first_event_at), stream_id`, projectID, sessionID)
	if err != nil {
		return nil, false, fmt.Errorf("recordings: read streams of session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	var (
		out     []Stream
		counted bool
	)
	for rows.Next() {
		var (
			s Stream
			c uint8
		)
		if err := rows.Scan(&s.StreamID, &s.StartedAt, &s.EndedAt, &s.PageURL, &s.ChunkCount, &s.MaxSeq, &s.Bytes, &c); err != nil {
			return nil, false, fmt.Errorf("recordings: scan stream: %w", err)
		}
		counted = counted || c == 1
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("recordings: read streams of session %s: %w", sessionID, err)
	}
	return out, counted, nil
}

// ChunkMeta is one saved chunk's row, enough to fetch and describe it.
type ChunkMeta struct {
	Seq                       uint32
	FirstEventAt, LastEventAt time.Time
	Object                    string
	ObjectOffset              uint64
	Bytes                     uint32
}

// ReadChunkMeta reads up to limit of a stream's chunks from seq from on, in seq order.
func ReadChunkMeta(ctx context.Context, ch driver.Conn, projectID, sessionID, streamID string, from uint32, limit int) ([]ChunkMeta, error) {
	rows, err := ch.Query(ctx, `
		SELECT seq, first_event_at, last_event_at, object, object_offset, bytes
		FROM recording_chunks FINAL
		WHERE project_id = ? AND session_id = toUUID(?) AND stream_id = toUUID(?) AND seq >= ?
		ORDER BY seq
		LIMIT ?`, projectID, sessionID, streamID, from, limit)
	if err != nil {
		return nil, fmt.Errorf("recordings: read chunks of stream %s: %w", streamID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []ChunkMeta
	for rows.Next() {
		var m ChunkMeta
		if err := rows.Scan(&m.Seq, &m.FirstEventAt, &m.LastEventAt, &m.Object, &m.ObjectOffset, &m.Bytes); err != nil {
			return nil, fmt.Errorf("recordings: scan chunk: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recordings: read chunks of stream %s: %w", streamID, err)
	}
	return out, nil
}

// ReadChunks reads the bytes of chunks, in their order, with one read for each run of
// neighbours in a file. A chunk whose file is gone comes back nil.
func ReadChunks(ctx context.Context, store Store, chunks []ChunkMeta) ([][]byte, error) {
	out := make([][]byte, len(chunks))
	for i := 0; i < len(chunks); {
		first, end := chunks[i], chunks[i].ObjectOffset
		n := i
		for ; n < len(chunks) && chunks[n].Object == first.Object && chunks[n].ObjectOffset == end; n++ {
			end += uint64(chunks[n].Bytes)
		}
		data, err := store.Get(ctx, first.Object, int64(first.ObjectOffset), int64(end-first.ObjectOffset))
		switch {
		case errors.Is(err, s3store.ErrNotFound):
			// Deleted since its rows were read: an erasure, purge or retention between
			// the two. Worth a look if it recurs, since the rows then outlive their file.
			slog.WarnContext(ctx, "a recording file is gone; its chunks are skipped",
				slog.String("object", first.Object), slog.Int("chunks", n-i))
		case err != nil:
			return nil, fmt.Errorf("recordings: read chunks: %w", err)
		default:
			for ; i < n; i++ {
				size := chunks[i].Bytes
				out[i], data = data[:size:size], data[size:]
			}
		}
		i = n
	}
	return out, nil
}

// ReadFlaggedSessions counts the project's sessions counted in [from, to) whose
// counting chunk came from a datacenter network, by the day each session started.
func ReadFlaggedSessions(ctx context.Context, ch driver.Conn, projectID string, from, to time.Time) (int64, error) {
	var n uint64
	if err := ch.QueryRow(ctx, `
		SELECT uniqExact(session_id)
		FROM recording_chunks
		WHERE project_id = ? AND counted = 1 AND bot = 1 AND session_day >= toDate(?) AND session_day < toDate(?)`,
		projectID, from.UTC(), to.UTC()).Scan(&n); err != nil {
		return 0, fmt.Errorf("recordings: count flagged sessions of project %s: %w", projectID, err)
	}
	return int64(n), nil
}

// EstimateSessions counts the project's sessions since then that replay could have
// recorded: web sessions with tracking consent (not cookieless), not a bot's, and
// at least minDuration long by their events. A bot tag on any event makes the whole
// session a bot's, as the insights read it.
func EstimateSessions(ctx context.Context, ch driver.Conn, projectID string, since time.Time, minDuration time.Duration) (int64, error) {
	var n uint64
	if err := ch.QueryRow(ctx, `
		SELECT count() FROM (
			SELECT session_id
			FROM events
			WHERE project_id = ? AND occur_time >= ? AND platform = 'web'
				AND session_id != toUUID('00000000-0000-0000-0000-000000000000')
				AND NOT startsWith(distinct_id, 'cookieless-')
			GROUP BY session_id
			HAVING max(bot) = 0 AND dateDiff('millisecond', min(occur_time), max(occur_time)) >= ?
		)`, projectID, since.UTC(), minDuration.Milliseconds()).Scan(&n); err != nil {
		return 0, fmt.Errorf("recordings: estimate sessions of project %s: %w", projectID, err)
	}
	return int64(n), nil
}

// CountedSessions returns which of sessionIDs have a counted recording in the
// project: the sessions the dashboard can open in replay.
func CountedSessions(ctx context.Context, ch driver.Conn, projectID string, sessionIDs []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(sessionIDs) == 0 {
		return out, nil
	}
	rows, err := ch.Query(ctx, `
		SELECT toString(session_id)
		FROM recording_sessions
		WHERE project_id = ? AND has(?, toString(session_id))
		GROUP BY session_id
		HAVING max(counted) = 1`, projectID, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("recordings: read counted sessions of project %s: %w", projectID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("recordings: scan counted session: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recordings: read counted sessions of project %s: %w", projectID, err)
	}
	return out, nil
}
