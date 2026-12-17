package events

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

var (
	copiesSkippedCounter metric.Int64Counter
	lookupFailedCounter  metric.Int64Counter
)

// Reasons an event is left out of an insert.
const (
	skippedStored   = "stored"   // events already held it
	skippedRepeated = "repeated" // another row of the same insert is the same event
)

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/app/workers/events")
	copiesSkippedCounter, _ = meter.Int64Counter(
		"events.copies_skipped_total",
		metric.WithDescription("Events left out of an insert, so no table a view fills counts them twice: reason=stored means events already held them, reason=repeated that another row of the same insert is the same event."),
	)
	lookupFailedCounter, _ = meter.Int64Counter(
		"events.stored_lookup_failed_total",
		metric.WithDescription("Lookups of already stored events that failed. The insert goes ahead without the check, so the batch's copies are counted again."),
	)
}

// eventKey identifies an event within one insert. Rows with equal keys are the same event
// to events too: equal times share a minute of its sort key.
type eventKey struct {
	projectID, kind, id string
	sec                 int64
	nsec                int32
}

func keyOf(projectID string, e *eventsv1.Event) eventKey {
	at := e.GetOccurTime()
	return eventKey{
		projectID: projectID,
		kind:      e.GetKind(),
		id:        strings.ToLower(e.GetEventId()), // the same UUID in either case
		sec:       at.GetSeconds(),
		nsec:      at.GetNanos(),
	}
}

func (k eventKey) occurTime() time.Time { return time.Unix(k.sec, int64(k.nsec)).UTC() }

// lookupTimeout keeps a stalled lookup from using up the insert's time. Tests shorten it.
var lookupTimeout = 3 * time.Second

// storedSQL picks the rows of batch_events that events already holds. ClickHouse computes
// the minute on both sides, so a time it rounds its own way still matches. The query cache
// is off by name, since it keys a query on its text and not on its external tables: on a
// server that has it on, this query would get another batch's answer. The condition cache
// is off because no two batches ask the same thing, so its entries are never used again.
const storedSQL = `
WITH b AS (SELECT i, project_id, toStartOfMinute(occur_time) AS minute, kind, event_id FROM batch_events)
SELECT b.i, b.event_id
FROM (
	SELECT DISTINCT project_id, toStartOfMinute(occur_time) AS minute, kind, event_id
	FROM events
	WHERE (project_id, toStartOfMinute(occur_time), kind, event_id) IN (SELECT project_id, minute, kind, event_id FROM b)
) AS s
INNER JOIN b ON b.project_id = s.project_id AND b.minute = s.minute AND b.kind = s.kind AND b.event_id = s.event_id
SETTINGS use_query_cache = 0, use_query_condition_cache = 0`

// stored reports which of keys events already holds. Each row of the answer names an
// event with its position, so an answer that isn't about keys is an error, not a skip.
func (p *Processor) stored(ctx context.Context, keys []eventKey) ([]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	batch, err := ext.NewTable("batch_events",
		ext.Column("i", "UInt32"),
		ext.Column("project_id", "String"),
		ext.Column("occur_time", "DateTime64(3)"),
		ext.Column("kind", "String"),
		ext.Column("event_id", "UUID"))
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		if err := batch.Append(uint32(i), k.projectID, k.occurTime(), k.kind, k.id); err != nil {
			return nil, err
		}
	}
	rows, err := p.ch.Query(ch.Context(ctx, ch.WithExternalTable(batch)), storedSQL)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close the stored events lookup", slogx.Error(err))
		}
	}()
	found := make([]bool, len(keys))
	for rows.Next() {
		var i uint32
		var id uuid.UUID
		if err := rows.Scan(&i, &id); err != nil {
			return nil, err
		}
		if int(i) >= len(keys) || keys[i].id != id.String() {
			return nil, fmt.Errorf("the stored events lookup answered about event %s at position %d, which this batch doesn't hold", id, i)
		}
		found[i] = true
	}
	return found, rows.Err()
}

// markStored marks the events of msgs that events already holds. A message delivered
// before is left alone: the failure behind its redelivery can have stored its rows without
// every view getting them, and only inserting them again fills those views.
func (p *Processor) markStored(ctx context.Context, msgs []decoded) {
	var keys []eventKey
	for _, m := range msgs {
		if !m.redelivered {
			keys = append(keys, m.keys...)
		}
	}
	if len(keys) == 0 {
		return
	}
	found, err := p.stored(ctx, keys)
	if err != nil {
		slog.ErrorContext(ctx, "failed to look up stored events, so the insert takes them all", slogx.Error(err),
			slog.Int("messages", len(msgs)), slog.Int("events", len(keys)))
		telemetry.RecordError(ctx, err)
		lookupFailedCounter.Add(ctx, 1)
		return
	}
	for i := range msgs {
		if m := &msgs[i]; !m.redelivered {
			m.stored, found = found[:len(m.keys)], found[len(m.keys):]
		}
	}
}

func countSkipped(ctx context.Context, n int, reason string) {
	if n > 0 {
		copiesSkippedCounter.Add(ctx, int64(n), metric.WithAttributes(attribute.String("reason", reason)))
	}
}
