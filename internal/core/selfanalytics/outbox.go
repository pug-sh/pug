package selfanalytics

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// report is something that happened, which the project is told once.
type report struct {
	about    subject
	key      string // what it happened to, such as the customer who signed up: one report of each kind has it
	at       time.Time
	earliest time.Time     // that it can have happened, if at is only when pug noticed it
	event    proto.Message // one of the standard events, or nil for a kind of pug's own
	kind     string        // only without an event
	extra    props         // beside those of the event
}

// build returns the report's event as the outbox keeps it.
func (r report) build(customerID string) (kind string, content []byte, err error) {
	kind, properties := r.kind, props{}
	if r.event != nil {
		if kind, properties, err = standard(r.event); err != nil {
			return "", nil, err
		}
	}
	maps.Copy(properties, r.extra)
	e, err := newEvent(eventID(kind, r.key), customerID, sessionID(customerID, r.at), kind, r.at, properties)
	if err != nil {
		return "", nil, err
	}
	content, err = protojson.Marshal(e)
	return kind, content, err
}

// rows builds the outbox's rows for the reports, those that have to stay silent without the event. It leaves out those with
// nobody to tell them of, and those that make no valid event, which are in the error.
func (s *Service) rows(ctx context.Context, reports []report) (dbwrite.CreateSelfAnalyticsEventsParams, error) {
	rows := dbwrite.CreateSelfAnalyticsEventsParams{ProjectID: s.projectID}
	subjects := make([]subject, len(reports))
	for i, r := range reports {
		subjects[i] = r.about
	}
	told, err := persons(ctx, s.reads, subjects)
	if err != nil {
		return rows, err
	}
	var errs []error
	for _, r := range reports {
		person, ok := told[r.about]
		if !ok {
			continue
		}
		kind, content, err := r.build(person.CustomerID)
		if err != nil {
			errs = append(errs, failed(ctx, "build the event about "+r.key, err))
			continue
		}
		if silent(person, r.at) || !r.earliest.IsZero() && silent(person, r.earliest) {
			content = nil
		}
		rows.Kinds = append(rows.Kinds, kind)
		rows.Keys = append(rows.Keys, r.key)
		rows.CustomerIds = append(rows.CustomerIds, person.CustomerID)
		rows.Events = append(rows.Events, string(content))
	}
	return rows, errors.Join(errs...)
}

// store puts the reports into the outbox. Whatever the project was told already stays as it is.
func (s *Service) store(ctx context.Context, reports []report) error {
	rows, broken := s.rows(ctx, reports)
	if err := s.writes.CreateSelfAnalyticsEvents(ctx, rows); err != nil {
		return errors.Join(broken, failed(ctx, "store events", err))
	}
	return broken
}

// send hands the queue what waits in the outbox, and returns how many events that were. If the job stops before it has noted
// that, the next run sends the same events under the same ids, and ClickHouse keeps one of each.
func (s *Service) send(ctx context.Context) (sent int, err error) {
	for {
		// Before each page, since somebody can opt out while a long pass sends.
		if err := s.writes.EmptySelfAnalyticsEventsOfOptedOut(ctx, s.projectID); err != nil {
			return sent, failed(ctx, "empty what waits about whoever opted out", err)
		}
		rows, err := s.reads.ListUnsentSelfAnalyticsEvents(ctx, dbread.ListUnsentSelfAnalyticsEventsParams{ProjectID: s.projectID, PageSize: 500})
		if err != nil {
			return sent, failed(ctx, "list what waits", err)
		}
		if len(rows) == 0 {
			return sent, nil
		}
		events := make([]*eventsv1.Event, len(rows))
		marks := dbwrite.MarkSelfAnalyticsEventsSentParams{ProjectID: s.projectID}
		for i, row := range rows {
			events[i] = &eventsv1.Event{}
			if err := protojson.Unmarshal(row.Event, events[i]); err != nil {
				return sent, failed(ctx, "read a stored event", err, slog.String("kind", row.Kind), slog.String("key", row.Key))
			}
			marks.Kinds = append(marks.Kinds, row.Kind)
			marks.Keys = append(marks.Keys, row.Key)
		}
		if _, err := s.publisher.Publish(ctx, s.projectID, events); err != nil { // which has logged it
			return sent, err
		}
		if err := s.writes.MarkSelfAnalyticsEventsSent(ctx, marks); err != nil {
			return sent, failed(ctx, "note that events were sent", err)
		}
		sent += len(events)
	}
}
