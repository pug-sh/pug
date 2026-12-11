// Package recordings is the session replay index worker: it inserts each stored
// chunk's index record into recording_chunks.
package recordings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

type Processor struct {
	ch       driver.Conn
	store    corerecordings.Store
	erasures *dbread.Queries
}

// NewProcessor indexes chunks into ch, checking each against the erasure requests
// erasures reads. store is session replay's file storage, nil when none is
// configured.
func NewProcessor(ch driver.Conn, store corerecordings.Store, erasures *dbread.Queries) *Processor {
	return &Processor{ch: ch, store: store, erasures: erasures}
}

// ProcessMessage inserts one index record. A record that can't be read or misses
// what its row needs is permanent; a failed insert is retried.
func (p *Processor) ProcessMessage(ctx context.Context, data []byte) error {
	var rec workerrecordingsv1.ChunkIndexed
	if err := proto.Unmarshal(data, &rec); err != nil {
		return natsworker.NewPermanentError(fmt.Errorf("unmarshal recording index record: %w", err))
	}
	row, err := chunkRow(&rec)
	if err != nil {
		return natsworker.NewPermanentError(err)
	}
	if err := corerecordings.InsertChunks(ctx, p.ch, []corerecordings.ChunkRow{row}); err != nil {
		slog.ErrorContext(ctx, "failed to insert recording chunk", slogx.Error(err), slog.String("project_id", row.ProjectID))
		telemetry.RecordError(ctx, err)
		return err
	}
	return p.eraseIfCovered(ctx, row)
}

// eraseIfCovered erases the chunk's whole session when an erasure of its person
// covers it: one still pending or processing, or one that completed at or after the
// chunk arrived. Its session goes whole because recording_sessions folds every
// chunk's person into one row. The check runs after the insert: an erasure that
// starts later finds the row itself, and one that ran before the insert landed
// shows here. A failed check or erase is retried, and the insert repeats
// harmlessly.
func (p *Processor) eraseIfCovered(ctx context.Context, row corerecordings.ChunkRow) error {
	covered, err := p.erasures.EraseRequestCoversChunk(ctx, dbread.EraseRequestCoversChunkParams{
		ProjectID:  row.ProjectID,
		DistinctID: row.DistinctID,
		ReceivedAt: postgres.NewTimestamptz(row.ReceivedAt),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to check a recording chunk against erasures", slogx.Error(err), slog.String("project_id", row.ProjectID))
		telemetry.RecordError(ctx, err)
		return err
	}
	if !covered {
		return nil
	}
	if p.store == nil {
		slog.WarnContext(ctx, "an erased person's recording objects stay until retention: no file storage is configured",
			slog.String("project_id", row.ProjectID))
	}
	if err := corerecordings.EraseSession(ctx, p.ch, p.store, row.ProjectID, row.SessionID, row.SessionDay); err != nil {
		slog.ErrorContext(ctx, "failed to erase a covered recording session", slogx.Error(err), slog.String("project_id", row.ProjectID))
		telemetry.RecordError(ctx, err)
		return err
	}
	slog.InfoContext(ctx, "erased a recording session an erasure covers", slog.String("project_id", row.ProjectID))
	return nil
}

func chunkRow(rec *workerrecordingsv1.ChunkIndexed) (corerecordings.ChunkRow, error) {
	switch {
	case rec.GetProjectId() == "":
		return corerecordings.ChunkRow{}, errors.New("recording index record has no project_id")
	case rec.GetSessionId() == "" || rec.GetStreamId() == "":
		return corerecordings.ChunkRow{}, errors.New("recording index record has no session_id or stream_id")
	case rec.GetOrgId() == "":
		// The org limit's rebuild counts a chunk by its org.
		return corerecordings.ChunkRow{}, errors.New("recording index record has no org_id")
	case rec.GetSessionStartTime() == nil || rec.GetStreamStartTime() == nil ||
		rec.GetFirstEventTime() == nil || rec.GetLastEventTime() == nil || rec.GetReceiveTime() == nil:
		// A missing time would read as 1970.
		return corerecordings.ChunkRow{}, errors.New("recording index record is missing a time")
	case rec.GetSequenceNumber() < 0 || rec.GetRageClickCount() < 0 || rec.GetDeadClickCount() < 0 || rec.GetSizeBytes() < 0:
		// The table's columns are unsigned.
		return corerecordings.ChunkRow{}, errors.New("recording index record has a negative seq, count or size")
	}
	// The checks above make each unsigned conversion below exact.
	start := rec.GetSessionStartTime().AsTime().UTC()
	var counted, bot uint8
	if rec.GetCounted() {
		counted = 1
	}
	if rec.GetBot() {
		bot = 1
	}
	return corerecordings.ChunkRow{
		ProjectID:        rec.GetProjectId(),
		OrgID:            rec.GetOrgId(),
		SessionDay:       time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC),
		SessionID:        rec.GetSessionId(),
		StreamID:         rec.GetStreamId(),
		Seq:              uint32(rec.GetSequenceNumber()),
		DistinctID:       rec.GetDistinctId(),
		SessionStartedAt: start,
		StreamStartedAt:  rec.GetStreamStartTime().AsTime(),
		FirstEventAt:     rec.GetFirstEventTime().AsTime(),
		LastEventAt:      rec.GetLastEventTime().AsTime(),
		PageURL:          rec.GetPageUrl(),
		Platform:         corerecordings.PlatformName(rec.GetPlatform()),
		Trigger:          corerecordings.TriggerName(rec.GetTrigger()),
		RageClicks:       uint32(rec.GetRageClickCount()),
		DeadClicks:       uint32(rec.GetDeadClickCount()),
		Bytes:            uint32(min(rec.GetSizeBytes(), 1<<32-1)),
		Counted:          counted,
		Bot:              bot,
		SDKVersion:       rec.GetSdkVersion(),
		ReceivedAt:       rec.GetReceiveTime().AsTime(),
	}, nil
}
