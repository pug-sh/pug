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
	"github.com/pug-sh/pug/internal/deps/telemetry"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

type Processor struct {
	ch driver.Conn
}

func NewProcessor(ch driver.Conn) *Processor {
	return &Processor{ch: ch}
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
