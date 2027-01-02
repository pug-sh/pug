package selfanalytics

import (
	"cmp"
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/cookieless"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/wellknown"
)

// A batch goes out with this many events, or a second after its first one.
const batchSize = 100

// timeout is the most that sending a batch may take, and that Close waits.
const timeout = 5 * time.Second

// redisTimeout is the most that the look-ups of a batch in Redis may take together, and that one answer may. The last look-up can
// begin just before the time is over, so a batch waits for twice as long at most. Only a new connection to a slow Redis can take
// longer: it begins with several answers, which don't go by the time of the batch.
const redisTimeout = time.Second / 2

var droppedCounter metric.Int64Counter

func init() {
	droppedCounter, _ = otel.Meter("github.com/pug-sh/pug/internal/core/selfanalytics").Int64Counter(
		"self_analytics.events_dropped_total",
		metric.WithDescription("Live events about pug's customers that weren't sent. reason=full: more than 1,000 waited. reason=invalid: one breaks a rule of its contract, so the code that sends it is wrong. reason=person: Postgres couldn't say whom they are told of. reason=queue: NATS didn't take them. reason=stopped: the server stopped before their turn."),
	)
}

// Sender sends events as things happen, for what pug keeps no record of. The rest is the job's. It never holds up its caller:
// events wait in memory, and one that can't be sent is dropped and counted. A nil Sender does nothing.
type Sender struct {
	projectID string
	reads     *dbread.Queries
	sessions  *cookieless.Resolver
	publisher *coreevents.Publisher
	waiting   chan call
	giveUp    context.CancelFunc // ends run, also in the middle of a batch
	done      chan struct{}      // closed once run has ended
}

type call struct {
	about      subject
	kind       string
	properties props
	at         time.Time
	last       bool // not an event: Close puts it behind all of them
}

// NewSender returns nil when no project is set. Close ends it, and not ctx. Redis knows which session of an assistant goes on.
func NewSender(ctx context.Context, cfg Config, js jetstream.JetStream, pg dbread.DBTX, rd *redis.Client) *Sender {
	if cfg.ProjectID == "" {
		return nil
	}
	ctx, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	s := &Sender{
		projectID: cfg.ProjectID,
		reads:     dbread.New(pg),
		sessions:  cookieless.New(rd.WithTimeout(redisTimeout)), // a read that waits doesn't go by its context
		publisher: coreevents.NewPublisher(js),
		waiting:   make(chan call, 1000),
		giveUp:    giveUp,
		done:      make(chan struct{}),
	}
	go s.run(ctx)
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

// Close sends what still waits. After timeout it gives up and drops the rest. ctx may be canceled already, as that of a server
// that stops is. Whatever is sent later is lost.
func (s *Sender) Close(ctx context.Context) {
	if s == nil {
		return
	}
	defer s.giveUp() // the server closes Postgres and the queue next
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	select {
	case s.waiting <- call{last: true}:
	case <-ctx.Done():
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		left := s.takeAll()
		drop(ctx, "stopped", left)
		slog.WarnContext(ctx, "stopped before all events about customers were sent", slog.Int("waiting", left))
	}
}

// takeAll empties waiting, and returns how many events were in it.
func (s *Sender) takeAll() (events int) {
	for {
		select {
		case c := <-s.waiting:
			if !c.last {
				events++
			}
		default:
			return events
		}
	}
}

func (s *Sender) run(ctx context.Context) {
	defer close(s.done)
	for more := true; more; {
		var batch []call
		if batch, more = s.next(ctx); len(batch) > 0 {
			s.send(ctx, batch)
		}
	}
}

// next waits for the next batch. more is false once Close was called and nothing waits any more, or Close gave up.
func (s *Sender) next(ctx context.Context) (batch []call, more bool) {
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
		case <-ctx.Done():
			return batch, false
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
		drop(ctx, "person", len(batch))
		return
	}
	lookups, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	var events []*eventsv1.Event
	for _, c := range batch {
		person, ok := told[c.about]
		if !ok || silent(person, c.at) {
			continue
		}
		id := uuid.Must(uuid.NewV7())
		e, err := newEvent(id, person.CustomerID, s.session(lookups, id, person.CustomerID, c), c.kind, c.at, c.properties)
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
	if _, err := s.publisher.Publish(ctx, s.projectID, events); err != nil { // which has logged it
		drop(ctx, "queue", len(events))
	}
}

// session returns the session of c, an event with this id about the customer. Each assistant has sessions of its own, which
// end as a visitor's without cookies do. It lists the tools by itself, so that starts none and makes none longer, and has the
// event's id for a session while none goes on. Without an answer from Redis, an assistant has one session a day.
func (s *Sender) session(ctx context.Context, id uuid.UUID, customerID string, c call) string {
	if !strings.HasPrefix(c.kind, "mcp_") {
		return sessionID(customerID, c.at)
	}
	whose := customerID + "|" + c.properties["clientName"].GetStringValue()
	if wellknown.Passive(c.kind) {
		running, _ := s.sessions.RunningSession(ctx, s.projectID, whose, c.at)
		return cmp.Or(running, id.String())
	}
	day, _ := s.sessions.DayOf(c.at)
	session, _ := s.sessions.SessionID(ctx, s.projectID, whose, day, c.at)
	return session
}

func drop(ctx context.Context, reason string, events int) {
	droppedCounter.Add(ctx, int64(events), metric.WithAttributes(attribute.String("reason", reason)))
}
