package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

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

// maxInserts bounds the INSERTs one fetch may send once ClickHouse refuses its rows. In
// a full fetch of 250 messages, freeing every other project from one project's refused
// messages takes about 2 log2(projects) of them; the rest go to finding which of that
// project's messages ClickHouse refuses.
const maxInserts = 32

// ClickHouse error codes (src/Common/ErrorCodes.cpp).
const (
	codeTimeoutExceeded            = 159
	codeReadonly                   = 164
	codeTooManySimultaneousQueries = 202
	codeSocketTimeout              = 209
	codeMemoryLimitExceeded        = 241
	codeTableIsReadOnly            = 242
	codeNotEnoughSpace             = 243
	codeTooManyParts               = 252
	codeQueryWasCancelled          = 394
	codeKeeperException            = 999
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

// ProcessBatch stores the events of every message in data and returns one error per
// message: a PermanentError for a message that can never be stored, the error of the last
// INSERT that held a message not stored, else nil. Every message goes in one INSERT,
// split only when ClickHouse refuses its rows (see store).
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
	p.store(ctx, msgs, errs)
	return errs
}

// group is messages to insert together, and the error of the last INSERT that held them.
type group struct {
	msgs []decoded
	err  error
}

// store inserts msgs with one INSERT. When ClickHouse refuses the rows it was sent, the
// refusal may come from one message's data, such as dates spanning more partitions than
// one INSERT may write. store then inserts the messages again in two halves, each half
// the same way, a level at a time, until each refused message fails alone or maxInserts
// INSERTs are spent. The messages are sorted by project first, and a group holding
// several projects splits at the project boundary nearest its middle, so one project's
// messages stay together while every other project's are freed from them. A message not
// stored keeps a retryable error, as a refusal can also come from load.
//
// Any other failure ends the split, and every message not yet stored gets its error: an
// INSERT that got no answer, failed before sending, or was refused for the server's state
// (see refusal) says nothing about which rows a smaller INSERT would store.
func (p *Processor) store(ctx context.Context, msgs []decoded, errs []error) {
	if len(msgs) == 0 {
		return
	}
	left, refused, err := p.insertAll(ctx, msgs, errs)
	if err == nil {
		return
	}
	if !refused || len(left) == 1 {
		fail(left, err, errs)
		return
	}
	slog.WarnContext(ctx, "ClickHouse refused the rows of a shared insert, inserting its messages in smaller groups",
		slog.Int("messages", len(left)))
	left = slices.Clone(left)
	slices.SortStableFunc(left, func(a, b decoded) int {
		return strings.Compare(a.batch.GetProjectId(), b.batch.GetProjectId())
	})
	queue := halves(group{left, err})
	for inserts := 1; len(queue) > 0; {
		g := queue[0]
		queue = queue[1:]
		if inserts == maxInserts {
			fail(g.msgs, g.err, errs)
			continue
		}
		inserts++
		left, refused, err := p.insertAll(ctx, g.msgs, errs)
		switch {
		case err == nil:
		case !refused:
			fail(left, err, errs)
			for _, g := range queue {
				fail(g.msgs, err, errs)
			}
			return
		case len(left) == 1:
			slog.WarnContext(ctx, "ClickHouse refused the rows of a message on their own",
				slogx.Error(err),
				slog.String("project_id", left[0].batch.GetProjectId()),
				slog.Int("events", len(left[0].rows)))
			fail(left, err, errs)
		default:
			queue = append(queue, halves(group{left, err})...)
		}
	}
}

// halves splits g's messages, sorted by project, in two: at the project boundary nearest
// the middle when they hold several projects, else at the middle.
func halves(g group) []group {
	mid, cut := len(g.msgs)/2, 0
	for i := 1; i < len(g.msgs); i++ {
		if g.msgs[i].batch.GetProjectId() != g.msgs[i-1].batch.GetProjectId() &&
			(cut == 0 || distance(i, mid) < distance(cut, mid)) {
			cut = i
		}
	}
	if cut == 0 {
		cut = mid
	}
	return []group{{g.msgs[:cut], g.err}, {g.msgs[cut:], g.err}}
}

func distance(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

// fail gives each of msgs err.
func fail(msgs []decoded, err error, errs []error) {
	for _, m := range msgs {
		errs[m.idx] = err
	}
}

// refusal reports whether err is ClickHouse refusing the rows an INSERT sent it, which a
// smaller INSERT may avoid: any exception but those that describe the server, not the
// rows. TOO_MANY_PARTS is both: the rows when one INSERT spans more partitions than
// max_partitions_per_insert_block allows, the server when merges or part cleanup fall
// behind.
func refusal(err error) bool {
	e, ok := errors.AsType[*ch.Exception](err)
	if !ok {
		return false
	}
	switch e.Code {
	case codeTimeoutExceeded, codeReadonly, codeTooManySimultaneousQueries, codeSocketTimeout,
		codeMemoryLimitExceeded, codeTableIsReadOnly, codeNotEnoughSpace, codeQueryWasCancelled,
		codeKeeperException:
		return false
	case codeTooManyParts:
		return strings.Contains(e.Message, "Too many partitions for single INSERT block")
	}
	return true
}

// insertAll inserts msgs with one INSERT, leaving out each message with a row Append
// refuses: such a message can never be stored, so it gets a PermanentError in errs. It
// returns the messages of its last INSERT, whether ClickHouse refused their rows (see
// refusal), and that INSERT's error.
func (p *Processor) insertAll(ctx context.Context, msgs []decoded, errs []error) ([]decoded, bool, error) {
	for len(msgs) > 0 {
		bad, refused, err := p.insert(ctx, msgs)
		if bad < 0 {
			return msgs, refused, err
		}
		errs[msgs[bad].idx] = err
		msgs = slices.Delete(msgs, bad, bad+1)
	}
	return nil, false, nil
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
	}
	return m, nil
}

// insert sends every row of msgs as one INSERT. A failed Append voids the whole
// ClickHouse batch, so then it returns the index of the message the row came from and
// sends nothing; otherwise it returns -1, whether ClickHouse refused the rows it was sent
// (see refusal), and the INSERT's error.
func (p *Processor) insert(ctx context.Context, msgs []decoded) (int, bool, error) {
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
	chBatch, err := p.ch.PrepareBatch(ch.Context(ctx, ch.WithSettings(ch.Settings{"async_insert": 0})), chq.EventsInsertStmt)
	if err != nil {
		slog.ErrorContext(ctx, "failed to prepare ClickHouse batch", slogx.Error(err), slog.Int("messages", len(msgs)), slog.Int("events", events))
		telemetry.RecordError(ctx, err)
		return -1, false, err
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
				return j, false, natsworker.NewPermanentError(err).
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
		return -1, refusal(err), err
	}

	slog.InfoContext(ctx, "inserted events into ClickHouse",
		slog.Int("messages", len(msgs)),
		slog.Int("events", events))

	return -1, false, nil
}
