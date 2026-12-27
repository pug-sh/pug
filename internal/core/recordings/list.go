package recordings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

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
