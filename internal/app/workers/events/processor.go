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
	idx         int
	batch       *eventsv1.EventBatch
	redelivered bool
	rows        [][]any
	keys        []eventKey // one per row
	stored      []bool     // one per row once looked up: the events table already holds it
}

// left reports how many of the message's rows aren't stored yet.
func (m decoded) left() int {
	n := len(m.rows)
	for _, s := range m.stored {
		if s {
			n--
		}
	}
	return n
}

// Message is one EventBatch from the stream.
type Message struct {
	Data []byte
	// Redelivered means an earlier delivery may have stored some of the message's events
	// in events without every view having them.
	Redelivered bool
}

// ProcessBatch stores the events of every message in data with one INSERT and returns
// one error per message: a PermanentError for a message that can never be stored, the
// INSERT's error for each message it held, else nil. It leaves out an event the events table
// already holds, unless the event's message was delivered before.
func (p *Processor) ProcessBatch(ctx context.Context, data []Message) []error {
	errs := make([]error, len(data))
	var msgs []decoded
	for i, d := range data {
		m, err := decode(ctx, d.Data)
		if err != nil {
			errs[i] = err
			continue
		}
		if len(m.rows) > 0 {
			m.idx = i
			m.redelivered = d.Redelivered
			msgs = append(msgs, m)
		}
	}
	p.markStored(ctx, msgs)
	// A message with nothing left to insert is settled here, whatever the insert does:
	// redelivered, it would insert its events again.
	settled, events := 0, 0
	msgs = slices.DeleteFunc(msgs, func(m decoded) bool {
		if m.left() > 0 {
			return false
		}
		settled++
		events += len(m.rows)
		return true
	})
	if settled > 0 {
		slog.InfoContext(ctx, "settled messages whose events are all stored",
			slog.Int("messages", settled), slog.Int("events", events))
		countSkipped(ctx, events, skippedStored)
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

	m := decoded{
		batch: batch,
		rows:  make([][]any, 0, len(batch.GetEvents())),
		keys:  make([]eventKey, 0, len(batch.GetEvents())),
	}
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

		promoted, autoProps := chq.SplitPromotedAutoProperties(e.GetAutoProperties())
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
		m.keys = append(m.keys, keyOf(batch.GetProjectId(), e))
	}
	return m, nil
}

// insert sends the rows of msgs that aren't stored yet as one INSERT, an event that comes
// more than once going in once. A failed Append voids the whole ClickHouse batch, so then
// it returns the index of the message the row came from and sends nothing; otherwise it
// returns -1 and the INSERT's error.
func (p *Processor) insert(ctx context.Context, msgs []decoded) (int, error) {
	// Repeats are found again on every call: once a bad message is gone, a repeat of a row it
	// held is no repeat. They are found after the stored rows are passed over, or a stored copy
	// could stand in for a redelivered message's row, which would then be dropped as a repeat.
	type rowAt struct{ msg, row int }
	var rows []rowAt
	stored, repeated := 0, 0
	seen := make(map[eventKey]struct{})
	for j, m := range msgs {
		for i, key := range m.keys {
			if m.stored != nil && m.stored[i] {
				stored++
				continue
			}
			if _, ok := seen[key]; ok {
				repeated++
				continue
			}
			seen[key] = struct{}{}
			rows = append(rows, rowAt{j, i})
		}
	}
	events := len(rows)

	// insert_time is omitted; ClickHouse fills it via DEFAULT now64(3).
	//
	// The copies that still get in, such as a redelivered message's events, collapse in
	// events when its parts merge: it is a ReplacingMergeTree(insert_time) ordered by
	// (project_id, toStartOfMinute(occur_time), kind, event_id). Read queries rely on that
	// eventual consistency rather than SELECT ... FINAL. The tables its views fill keep them.
	//
	// The lookup and the merge both rest on clients sending the same occur_time on retries.
	// occur_time is required by proto validation (enforced in publisher.go before events
	// reach NATS). One that crosses a minute boundary is another key, which neither
	// recognizes. One that crosses a month boundary also lands in another partition
	// (PARTITION BY toYYYYMM(occur_time)), and ReplacingMergeTree never deduplicates across
	// partitions, producing permanent duplicates.

	// Synchronous: the worker already batches, and a failed async flush fails every insert
	// that shared it, so a message retried alone could still fail on another's data.
	chBatch, err := p.ch.PrepareBatch(ch.Context(ctx, ch.WithSettings(ch.Settings{"async_insert": 0})), chq.EventsInsertStmt)
	if err != nil {
		slog.ErrorContext(ctx, "failed to prepare ClickHouse batch", slogx.Error(err), slog.Int("messages", len(msgs)), slog.Int("events", events))
		telemetry.RecordError(ctx, err)
		return -1, err
	}

	defer clickhouse.AbortUnsent(ctx, chBatch, slog.Int("messages", len(msgs)))

	for _, at := range rows {
		m := msgs[at.msg]
		if err := chBatch.Append(m.rows[at.row]...); err != nil {
			e := m.batch.GetEvents()[at.row]
			slog.ErrorContext(ctx, "failed to append event to batch", slogx.Error(err), slog.String("project_id", m.batch.GetProjectId()), slog.String("event_id", e.GetEventId()), slog.Int("event_index", at.row))
			telemetry.RecordError(ctx, err)
			// Append builds the batch in memory and only fails on encode-time
			// errors (Variant slot mismatch, type drift, oversized buffer).
			// Retry will not fix these; DLQ on first delivery.
			return at.msg, natsworker.NewPermanentError(err).
				With("worker", "events").
				With("project_id", m.batch.GetProjectId()).
				With("event_id", e.GetEventId()).
				With("event_index", strconv.Itoa(at.row))
		}
	}

	if err := chBatch.Send(); err != nil {
		slog.ErrorContext(ctx, "failed to send ClickHouse batch", slogx.Error(err), slog.Int("messages", len(msgs)), slog.Int("events", events))
		telemetry.RecordError(ctx, err)
		return -1, err
	}

	// Counted only now: a failed insert sends its messages back to insert everything.
	countSkipped(ctx, stored, skippedStored)
	countSkipped(ctx, repeated, skippedRepeated)
	slog.InfoContext(ctx, "inserted events into ClickHouse",
		slog.Int("messages", len(msgs)),
		slog.Int("events", events),
		slog.Int("stored", stored),
		slog.Int("repeated", repeated))

	return -1, nil
}
