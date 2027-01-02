package recordings

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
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
	// Summarizing every session takes gigabytes in a big project, so the page's sessions
	// are picked first, by the columns that take little.
	page := chq.NewQuery().
		Select("session_day", "session_id").
		From("recording_sessions").
		Where(chq.Eq("project_id", projectID)).
		GroupBy("session_day", "session_id").
		Having("max(counted) = 1").
		OrderBy("min(first_at) DESC", "session_id DESC").
		Limit(int64(pageSize) + 1)
	if f.DistinctID != "" {
		// distinct_id is any() of the session's chunks: one identify mid-session gives
		// it two, so match the chunks.
		page.With("persons_sessions", chq.NewQuery().
			Select("session_id").
			From("recording_chunks").
			Where(chq.Eq("project_id", projectID), chq.Eq("distinct_id", f.DistinctID))).
			Where(chq.RawCond("session_id IN (SELECT session_id FROM persons_sessions)"))
	}
	if f.PageContains != "" {
		// pages stops at 50 URLs a session, so match the chunks.
		page.With("page_sessions", chq.NewQuery().
			Select("session_id").
			From("recording_chunks").
			Where(chq.Eq("project_id", projectID), chq.RawCond("positionCaseInsensitiveUTF8(page_url, ?) > 0", f.PageContains))).
			Where(chq.RawCond("session_id IN (SELECT session_id FROM page_sessions)"))
	}
	chq.SessionBotHaving(page, f.IncludeBots)
	if f.RageClicks {
		page.Having("arraySum(maxMapMerge(rage).2) > 0")
	}
	if f.DeadClicks {
		page.Having("arraySum(maxMapMerge(dead).2) > 0")
	}
	if f.MinDuration > 0 {
		ms := f.MinDuration.Milliseconds()
		if f.MinDuration%time.Millisecond > 0 {
			ms++
		}
		page.HavingExpr("dateDiff('millisecond', min(first_at), max(last_at)) >= ?", ms)
	}
	if !f.From.IsZero() {
		from := chq.Gte("min(first_at)", f.From)
		page.HavingExpr(from.SQL(), from.Args()...)
	}
	if !f.To.IsZero() {
		to := chq.Lt("min(first_at)", f.To)
		page.HavingExpr(to.SQL(), to.Args()...)
	}
	if after != nil {
		page.HavingExpr("(toUnixTimestamp64Milli(min(first_at)), session_id) < (?, toUUID(?))", after.FirstAt.UnixMilli(), after.SessionID)
	}

	q := sessionSummaries(projectID).
		With("page", page).
		Where(chq.RawCond("(session_day, session_id) IN (SELECT session_day, session_id FROM page)")).
		OrderBy("min(first_at) DESC", "session_id DESC")
	rows, err := query(ctx, ch, q)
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
	q := chq.NewQuery().
		Select(
			"toString(stream_id)",
			"min(first_event_at)",
			"max(last_event_at)",
			"argMinIf(page_url, seq, page_url != '')",
			"toUInt32(count())",
			"max(seq)",
			"toInt64(sum(bytes))",
			"max(counted)",
		).
		From("recording_chunks FINAL").
		Where(chq.Eq("project_id", projectID), chq.Eq("session_id", sessionID)).
		GroupBy("stream_id").
		OrderBy("min(first_event_at)", "stream_id")
	rows, err := query(ctx, ch, q)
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
	q := chq.NewQuery().
		Select("seq", "first_event_at", "last_event_at", "object", "object_offset", "bytes").
		From("recording_chunks FINAL").
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("session_id", sessionID),
			chq.Eq("stream_id", streamID),
			chq.Gte("seq", from),
		).
		OrderBy("seq").
		Limit(int64(limit))
	rows, err := query(ctx, ch, q)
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
	q := chq.NewQuery().
		Select("uniqExact(session_id)").
		From("recording_chunks").
		Where(chq.Eq("project_id", projectID), chq.Eq("counted", 1), chq.Eq("bot", 1), startedIn(from, to))
	var n uint64
	if err := queryRow(ctx, ch, q, &n); err != nil {
		return 0, fmt.Errorf("recordings: count flagged sessions of project %s: %w", projectID, err)
	}
	return int64(n), nil
}

// EstimateSessions counts the project's sessions since then that replay could have
// recorded: web sessions with tracking consent (not cookieless), not a bot's, and
// at least minDuration long by their active events. A bot tag on any event, passive
// or not, makes the whole session a bot's, as the insights read it.
func EstimateSessions(ctx context.Context, ch driver.Conn, projectID string, since time.Time, minDuration time.Duration) (int64, error) {
	recordable := chq.NewQuery().
		Select("session_id").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Gte("occur_time", since),
			chq.Eq("platform", "web"),
			chq.Neq("session_id", uuid.Nil.String()),
			chq.RawCond("NOT startsWith(distinct_id, 'cookieless-')"),
		).
		GroupBy("session_id").
		HavingExpr("dateDiff('millisecond', min(occur_time), max(occur_time)) >= ?", minDuration.Milliseconds())
	chq.SessionsOf(recordable, "", chq.Active(""), false)
	q := chq.NewQuery().With("recordable", recordable).Select("count()").From("recordable")
	var n uint64
	if err := queryRow(ctx, ch, q, &n); err != nil {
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
	q := chq.NewQuery().
		Select("toString(session_id)").
		From("recording_sessions").
		Where(chq.Eq("project_id", projectID), chq.In("toString(session_id)", sessionIDs)).
		GroupBy("session_id").
		Having("max(counted) = 1")
	rows, err := query(ctx, ch, q)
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
