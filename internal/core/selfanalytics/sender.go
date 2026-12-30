package selfanalytics

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	coreevents "github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// A batch goes out with this many events, or a second after its first one.
const batchSize = 100

// timeout is the most that sending a batch may take, and that Close waits.
const timeout = 5 * time.Second

var droppedCounter metric.Int64Counter

func init() {
	droppedCounter, _ = otel.Meter("github.com/pug-sh/pug/internal/core/selfanalytics").Int64Counter(
		"self_analytics.events_dropped_total",
		metric.WithDescription("Live events about pug's customers that weren't sent. reason=full: more than 1,000 waited. reason=invalid: one breaks a rule of its contract, so the code that sends it is wrong. reason=person: Postgres couldn't say whom they are told of. reason=queue: NATS didn't take them."),
	)
}

// Sender sends events as things happen, for what pug keeps no record of. The rest is the job's. It never holds up its caller:
// events wait in memory, and one that can't be sent is dropped and counted. A nil Sender does nothing.
type Sender struct {
	projectID string
	reads     *dbread.Queries
	publisher *coreevents.Publisher
	waiting   chan call
	done      chan struct{} // closed once the last event was sent
}

type call struct {
	about      subject
	kind       string
	properties map[string]*commonv1.PropertyValue
	at         time.Time
	last       bool // not an event: Close puts it behind all of them
}

// NewSender returns nil when no project is set. Close ends it, and not ctx.
func NewSender(ctx context.Context, cfg Config, js jetstream.JetStream, pg *pgxpool.Pool) *Sender {
	if cfg.ProjectID == "" {
		return nil
	}
	s := &Sender{
		projectID: cfg.ProjectID,
		reads:     dbread.New(pg),
		publisher: coreevents.NewPublisher(js),
		waiting:   make(chan call, 1000),
		done:      make(chan struct{}),
	}
	go s.run(context.WithoutCancel(ctx))
	return s
}

// Send tells of something that a customer did just now. The event is one of the standard ones in proto/common/events/v1.
func (s *Sender) Send(ctx context.Context, customerID string, event proto.Message) {
	s.put(ctx, subject{customerID: customerID}, event)
}

// SendForOrg is Send for something done with an organization's private key, which names nobody. The first admin stands for it.
func (s *Sender) SendForOrg(ctx context.Context, orgID string, event proto.Message) {
	s.put(ctx, subject{orgID: orgID}, event)
}

func (s *Sender) put(ctx context.Context, about subject, event proto.Message) {
	if s == nil {
		return
	}
	kind, properties, err := standard(event)
	if err != nil {
		slog.WarnContext(ctx, "dropped an event about a customer", slogx.Error(err))
		drop(ctx, "invalid", 1)
		return
	}
	select {
	case s.waiting <- call{about: about, kind: kind, properties: properties, at: time.Now()}:
	default:
		drop(ctx, "full", 1)
	}
}

// Close sends what still waits, unless that takes longer than timeout. ctx may be canceled already, as that of a server that
// stops is. Whatever is sent later is lost.
func (s *Sender) Close(ctx context.Context) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	select {
	case s.waiting <- call{last: true}:
	case <-ctx.Done():
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		slog.WarnContext(ctx, "stopped before all events about customers were sent", slog.Int("waiting", len(s.waiting)))
	}
}

func (s *Sender) run(ctx context.Context) {
	defer close(s.done)
	for more := true; more; {
		var batch []call
		if batch, more = s.next(); len(batch) > 0 {
			s.send(ctx, batch)
		}
	}
}

// next waits for the next batch. more is false once Close was called and nothing waits any more.
func (s *Sender) next() (batch []call, more bool) {
	var enough <-chan time.Time
	for len(batch) < batchSize {
		select {
		case c := <-s.waiting:
			if c.last {
				return batch, false
			}
			if batch = append(batch, c); enough == nil {
				enough = time.After(time.Second)
			}
		case <-enough:
			return batch, true
		}
	}
	return batch, true
}

func (s *Sender) send(ctx context.Context, batch []call) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx, span := otel.Tracer("selfanalytics").Start(ctx, "self_analytics.send")
	defer span.End()

	subjects := make([]subject, len(batch))
	for i, c := range batch {
		subjects[i] = c.about
	}
	told, err := persons(ctx, s.reads, subjects)
	if err != nil {
		_ = failed(ctx, "send live events", err)
		drop(ctx, "person", len(batch))
		return
	}
	var events []*eventsv1.Event
	for _, c := range batch {
		customerID, ok := told[c.about]
		if !ok {
			continue
		}
		e, err := newEvent(uuid.Must(uuid.NewV7()), customerID, c.kind, c.at, c.properties)
		if err != nil {
			_ = failed(ctx, "build a live event", err)
			drop(ctx, "invalid", 1)
			continue
		}
		events = append(events, e)
	}
	if len(events) == 0 {
		return
	}
	if err := s.publisher.Publish(ctx, s.projectID, events); err != nil { // which has logged it
		drop(ctx, "queue", len(events))
	}
}

func drop(ctx context.Context, reason string, events int) {
	droppedCounter.Add(ctx, int64(events), metric.WithAttributes(attribute.String("reason", reason)))
}
