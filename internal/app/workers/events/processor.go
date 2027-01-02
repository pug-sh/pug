package events

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	"buf.build/go/protovalidate"
	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

type Processor struct {
	ch driver.Conn
}

func NewProcessor(ch driver.Conn) *Processor {
	return &Processor{ch: ch}
}

type decoded struct {
	idx   int
	batch *eventsv1.EventBatch
	rows  [][]any
}

// ProcessBatch stores the events of every message in data with one INSERT and returns
// one error per message: a PermanentError for a message that can never be stored, the
// INSERT's error for each message it held, else nil.
func (p *Processor) ProcessBatch(ctx context.Context, data [][]byte) []error {
	errs := make([]error, len(data))
	var msgs []decoded
	for i, d := range data {
		m, err := decode(ctx, d)
		if err != nil {
			errs[i] = err
			continue
		}
		if len(m.rows) > 0 {
			m.idx = i
			msgs = append(msgs, m)
		}
	}
	for len(msgs) > 0 {
		bad, err := p.insert(ctx, msgs)
		if bad < 0 {
			for _, m := range msgs {
				errs[m.idx] = err
			}
			break
		}
		errs[msgs[bad].idx] = err
		msgs = slices.Delete(msgs, bad, bad+1)
	}
	return errs
}

// CheckEvent says why the worker refuses e, and with it the whole batch it is in. It is nil
// for an event the worker sends to ClickHouse.
func CheckEvent(e *eventsv1.Event) error {
	return protovalidate.Validate(e)
}

func decode(ctx context.Context, data []byte) (decoded, error) {
	batch := &eventsv1.EventBatch{}
	if err := proto.Unmarshal(data, batch); err != nil {
		slog.ErrorContext(ctx, "failed to unmarshal event batch", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return decoded{}, natsworker.NewPermanentError(err).
			With("worker", "events")
	}

	if err := protovalidate.Validate(batch); err != nil {
		slog.ErrorContext(ctx, "event batch failed validation", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return decoded{}, natsworker.NewPermanentError(err).
			With("worker", "events")
	}

	if len(batch.GetEvents()) == 0 {
		slog.WarnContext(ctx, "received empty event batch", slog.String("project_id", batch.GetProjectId()))
		return decoded{batch: batch}, nil
	}

	m := decoded{batch: batch, rows: make([][]any, 0, len(batch.GetEvents()))}
	for i, e := range batch.GetEvents() {
		if !e.HasOccurTime() {
			err := fmt.Errorf("event[%d]: occur_time is required for dedup", i)
			slog.ErrorContext(ctx, "event missing required occur_time",
				slogx.Error(err),
				slog.String("project_id", batch.GetProjectId()),
				slog.String("event_id", e.GetEventId()),
				slog.Int("event_index", i))
			telemetry.RecordError(ctx, err)
			return decoded{}, natsworker.NewPermanentError(err).
				With("worker", "events").
				With("project_id", batch.GetProjectId()).
				With("event_id", e.GetEventId()).
				With("distinct_id", e.GetDistinctId()).
				With("kind", e.GetKind())
		}

		promoted, autoProps := chq.SplitPromotedAutoProperties(e.GetKind(), e.GetAutoProperties())
		row := []any{
			e.GetEventId(),
			batch.GetProjectId(),
			e.GetDistinctId(),
			e.GetKind(),
			propertyValueMapToVariantMap(ctx, batch.GetProjectId(), autoProps),
			propertyValueMapToVariantMap(ctx, batch.GetProjectId(), e.GetCustomProperties()),
		}
		row = append(row, promoted.AppendArgs()...)
		row = append(row, e.GetOccurTime().AsTime(), e.GetSessionId())
		m.rows = append(m.rows, row)
	}
	return m, nil
}

// insert sends every row of msgs as one INSERT. A failed Append voids the whole
// ClickHouse batch, so then it returns the index of the message the row came from and
// sends nothing; otherwise it returns -1 and the INSERT's error.
func (p *Processor) insert(ctx context.Context, msgs []decoded) (int, error) {
	events := 0
	for _, m := range msgs {
		events += len(m.rows)
	}

	// insert_time is omitted; ClickHouse fills it via DEFAULT now64(3).
	//
	// Deduplication: the events table uses ReplacingMergeTree(insert_time),
	// which collapses rows with identical ORDER BY keys during background
	// merges, keeping the row with the highest insert_time. The ORDER BY key is:
	//   (project_id, toStartOfMinute(occur_time), kind, event_id)
	// Background merges collapse duplicates asynchronously; read queries rely
	// on eventual consistency rather than SELECT ... FINAL.
	//
	// As long as clients send the same occur_time on retries, the ORDER BY
	// key is identical and the retry is safely deduplicated regardless of
	// when it occurs.
	//
	// occur_time is required by proto validation (enforced in publisher.go
	// before events reach NATS). A different occur_time that crosses a minute
	// boundary creates a new sort-key bucket and dedup will not fire. If it
	// crosses a month boundary it also lands in a different partition
	// (PARTITION BY toYYYYMM(occur_time)), and ReplacingMergeTree never
	// deduplicates across partitions, producing permanent duplicates.

	// Synchronous: the worker already batches, and a failed async flush fails every insert
	// that shared it, so a message retried alone could still fail on another's data.
	settings := clickhouse.WithTimeLimit(ctx, ch.Settings{"async_insert": 0})
	chBatch, err := p.ch.PrepareBatch(ch.Context(ctx, ch.WithSettings(settings)), chq.EventsInsertStmt)
	if err != nil {
		slog.ErrorContext(ctx, "failed to prepare ClickHouse batch", slogx.Error(err), slog.Int("messages", len(msgs)), slog.Int("events", events))
		telemetry.RecordError(ctx, err)
		return -1, err
	}

	defer clickhouse.AbortUnsent(ctx, chBatch, slog.Int("messages", len(msgs)))

	for j, m := range msgs {
		for i, row := range m.rows {
			if err := chBatch.Append(row...); err != nil {
				e := m.batch.GetEvents()[i]
				slog.ErrorContext(ctx, "failed to append event to batch", slogx.Error(err), slog.String("project_id", m.batch.GetProjectId()), slog.String("event_id", e.GetEventId()), slog.Int("event_index", i))
				telemetry.RecordError(ctx, err)
				// Append builds the batch in memory and only fails on encode-time
				// errors (Variant slot mismatch, type drift, oversized buffer).
				// Retry will not fix these; DLQ on first delivery.
				return j, natsworker.NewPermanentError(err).
					With("worker", "events").
					With("project_id", m.batch.GetProjectId()).
					With("event_id", e.GetEventId()).
					With("event_index", strconv.Itoa(i))
			}
		}
	}

	if err := chBatch.Send(); err != nil {
		slog.ErrorContext(ctx, "failed to send ClickHouse batch", slogx.Error(err), slog.Int("messages", len(msgs)), slog.Int("events", events))
		telemetry.RecordError(ctx, err)
		return -1, err
	}

	slog.InfoContext(ctx, "inserted events into ClickHouse",
		slog.Int("messages", len(msgs)),
		slog.Int("events", events))

	return -1, nil
}
