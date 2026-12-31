// Package savedevents keeps a project's saved events: one name for several events that mean the same, such as "Signed up"
// for a view of /welcome or an account_created.
package savedevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// MaxPerProject is the most saved events a project has. The app's list of events and an assistant's hold all of them.
	MaxPerProject = 50
	// keepDeleted is how many of a project's deleted ones stay.
	keepDeleted = 100
	// maxEventsBytes is the most a saved event's events take as JSON. A chart holds up to 20 saved events, and ClickHouse
	// refuses a query of over 256 KiB.
	maxEventsBytes = 8 << 10
)

var (
	ErrNotFound = errors.New("saved event not found")
	// ErrChanged is a write at a version the saved event is no longer at.
	ErrChanged = errors.New("saved event changed since it was read")
	// ErrLimit is a create in a project that has MaxPerProject saved events.
	ErrLimit = errors.New("project has all the saved events it can have")
	// ErrNameTaken is a name that another of the project's saved events has, whatever its capitals.
	ErrNameTaken = errors.New("another saved event has the name")
	// ErrEventName is a name that an event of the project has. In a list of both, nobody could tell them apart.
	ErrEventName = errors.New("an event has the name")
	// ErrUnreadable is a saved event that is stored in a way this server can't read.
	ErrUnreadable = errors.New("saved event can't be read")
)

// InvalidError is a list of events that can't be stored. Message says what to change, for whoever sent it.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return "invalid saved event: " + e.Message }

// SavedEvent is one name for several events of a project.
type SavedEvent struct {
	ID, DisplayName string
	Events          []*commonv1.EventFilter // an event that fits any of them counts, and counts once
	Version         int64                   // counts the writes to it, from 1
	DeleteTime      time.Time               // zero unless it is deleted
	Tiles, Links    int                     // how many dashboard tiles and links to a chart have it, which only List counts
}

// Etag is the saved event's version as clients see it.
func (e SavedEvent) Etag() string { return strconv.FormatInt(e.Version, 10) }

// reader runs a project's ClickHouse query within the limits that every insight query has, as *insights.Executor does. It
// logs and records what goes wrong.
type reader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// database is a pool, or a transaction that a saved event is saved in.
type database interface {
	dbwrite.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Service stores the saved events of projects.
type Service struct {
	pg    database
	read  *dbread.Queries
	write *dbwrite.Queries
	ch    reader
}

// NewService reads from the primary too, so a saved event lists as soon as it is saved.
func NewService(pg database, ch reader) *Service {
	return &Service{pg: pg, read: dbread.New(pg), write: dbwrite.New(pg), ch: ch}
}

// List returns the project's saved events, by name, and with showDeleted the last deleted ones after them, without events. It
// counts what each of them is used in.
func (s *Service) List(ctx context.Context, projectID string, showDeleted bool) (_ []SavedEvent, err error) {
	defer func() { recordFailure(ctx, "list", err) }()
	rows, err := s.read.ListSavedEvents(ctx, dbread.ListSavedEventsParams{ProjectID: projectID, ShowDeleted: showDeleted})
	if err != nil {
		return nil, fmt.Errorf("list the saved events of project %s: %w", projectID, err)
	}
	uses, err := s.read.SavedEventUses(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("count the uses of project %s's saved events: %w", projectID, err)
	}
	saved := make([]SavedEvent, len(rows))
	for i, row := range rows {
		if saved[i], err = decode(row); err != nil {
			return nil, err
		}
		for _, use := range uses {
			if use.Kind == "@"+row.ID {
				saved[i].Tiles, saved[i].Links = int(use.Tiles), int(use.Links)
			}
		}
	}
	return saved, nil
}

// Create saves events under displayName, less the spaces around it. It returns ErrNameTaken when the project has a saved
// event of that name, even if it has no room for another or an event has come in under the name since, so a create sent
// twice says that the first one worked. It returns ErrEventName when only an event is called that, ErrLimit when the project
// has MaxPerProject saved events, and an InvalidError for events it can't store.
func (s *Service) Create(ctx context.Context, projectID, displayName string, events []*commonv1.EventFilter) (_ SavedEvent, err error) {
	displayName = strings.TrimSpace(displayName)
	// ClickHouse is asked before the project is locked, but an event of the name only counts if no saved event has it.
	nameErr := s.checkName(ctx, projectID, "", displayName)
	if nameErr != nil && !errors.Is(nameErr, ErrEventName) {
		return SavedEvent{}, nameErr
	}
	defer func() { recordFailure(ctx, "create", err) }()
	data, err := encode(events)
	if err != nil {
		return SavedEvent{}, err
	}
	var row dbwrite.SavedEvent
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		write := s.write.WithTx(tx)
		if err := write.LockProjectForSavedEvents(ctx, projectID); err != nil {
			return err
		}
		room, err := s.read.WithTx(tx).RoomForSavedEvent(ctx, dbread.RoomForSavedEventParams{DisplayName: displayName, ProjectID: projectID})
		if err != nil {
			return err
		}
		if room.NameTaken {
			return ErrNameTaken
		}
		if nameErr != nil {
			return nameErr
		}
		if room.Saved >= MaxPerProject {
			return ErrLimit
		}
		row, err = write.CreateSavedEvent(ctx, dbwrite.CreateSavedEventParams{
			ID: xid.New().String(), ProjectID: projectID, DisplayName: displayName, Events: data,
		})
		return err
	})
	if err != nil {
		return SavedEvent{}, writeError("create", err)
	}
	return decode(dbread.SavedEvent(row))
}

// Update replaces a saved event's name, less the spaces around it, unless displayName is "", and its events unless there are
// none. It returns ErrChanged when the saved event is no longer at version, ErrNotFound when the project has no such saved
// event, ErrNameTaken or ErrEventName when something else has the name, and an InvalidError for events it can't store.
func (s *Service) Update(
	ctx context.Context, projectID, id string, version int64, displayName string, events []*commonv1.EventFilter,
) (_ SavedEvent, err error) {
	displayName = strings.TrimSpace(displayName)
	if err := s.checkName(ctx, projectID, id, displayName); err != nil {
		return SavedEvent{}, err
	}
	defer func() { recordFailure(ctx, "update", err) }()
	var data []byte
	if len(events) > 0 {
		if data, err = encode(events); err != nil {
			return SavedEvent{}, err
		}
	}
	row, err := s.write.UpdateSavedEvent(ctx, dbwrite.UpdateSavedEventParams{
		DisplayName: displayName, SetEvents: len(events) > 0, Events: data, ProjectID: projectID, ID: id, Version: version,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SavedEvent{}, s.notAt(ctx, projectID, id)
	}
	if err != nil {
		return SavedEvent{}, writeError("update", err)
	}
	return decode(dbread.SavedEvent(row))
}

// Delete marks a saved event as deleted, and drops its events. It returns ErrChanged when the saved event is no longer at
// version, and ErrNotFound when the project has no such saved event.
func (s *Service) Delete(ctx context.Context, projectID, id string, version int64) (err error) {
	defer func() { recordFailure(ctx, "delete", err) }()
	deleted, err := s.write.DeleteSavedEvent(ctx, dbwrite.DeleteSavedEventParams{ProjectID: projectID, ID: id, Version: version})
	if err != nil {
		return writeError("delete", err)
	}
	if deleted == 0 {
		return s.notAt(ctx, projectID, id)
	}
	// The saved event is gone whatever becomes of this, and the next delete drops what this one leaves. So only the log and the
	// trace hear of a failure, also when the request was canceled meanwhile.
	if err := s.write.DropDeletedSavedEvents(ctx, dbwrite.DropDeletedSavedEventsParams{ProjectID: projectID, Keep: keepDeleted}); err != nil {
		recordFailure(context.WithoutCancel(ctx), "cleanup", fmt.Errorf("drop the oldest deleted saved events: %w", err))
	}
	return nil
}

// notAt says why a write at a version found no saved event: ErrChanged when the project has it, else ErrNotFound.
func (s *Service) notAt(ctx context.Context, projectID, id string) error {
	if _, err := s.name(ctx, projectID, id); err != nil {
		return err
	}
	return ErrChanged
}

// name is what a saved event is called. It returns ErrNotFound for a deleted one too.
func (s *Service) name(ctx context.Context, projectID, id string) (string, error) {
	name, err := s.read.SavedEventName(ctx, dbread.SavedEventNameParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("look for the saved event: %w", err)
	}
	return name, nil
}

// eventName is what an event can be called, as in common.v1.EventFilter.kind.
var eventName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// checkName returns ErrEventName when an event called name has come in, unless the saved event id has that name already: it
// was free when it got it, and it can still change. It logs and records what goes wrong.
func (s *Service) checkName(ctx context.Context, projectID, id, name string) error {
	if !eventName.MatchString(name) {
		return nil
	}
	if id != "" {
		current, err := s.name(ctx, projectID, id)
		if err != nil || current == name {
			recordFailure(ctx, "name", err)
			return err
		}
	}
	query, args, err := chq.NewQuery().Select("kind").From("event_names").
		Where(chq.Eq("project_id", projectID), chq.Eq("kind", name)).Limit(1).Build()
	if err != nil {
		err = fmt.Errorf("build the event name query: %w", err)
		recordFailure(ctx, "name", err)
		return err
	}
	var found bool
	// The reader records its own failures.
	if err := s.ch.EachRow(ctx, "saved event's name", projectID, query, args, func(driver.Rows) error {
		found = true
		return nil
	}); err != nil {
		return err
	}
	if found {
		return ErrEventName
	}
	return nil
}

// encode is a saved event's events as stored: a JSON array.
func encode(events []*commonv1.EventFilter) ([]byte, error) {
	list := make([]json.RawMessage, len(events))
	for i, event := range events {
		data, err := protojson.Marshal(event)
		if err != nil {
			return nil, fmt.Errorf("encode a saved event's event: %w", err)
		}
		list[i] = data
	}
	data, err := json.Marshal(list)
	if err != nil {
		return nil, fmt.Errorf("encode a saved event's events: %w", err)
	}
	if len(data) > maxEventsBytes {
		return nil, &InvalidError{Message: "The events' filters are too long. Keep them under 8 KiB in all, with fewer or shorter values."}
	}
	return data, nil
}

// decode drops the fields of an event that it doesn't know, so a server rolled back past a newer one still lists the newer
// one's saved events. It returns ErrUnreadable for anything else that it can't make out.
func decode(row dbread.SavedEvent) (SavedEvent, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(row.Events, &list); err != nil {
		return SavedEvent{}, fmt.Errorf("%w: the events of %s: %w", ErrUnreadable, row.ID, err)
	}
	events := make([]*commonv1.EventFilter, len(list))
	for i, data := range list {
		events[i] = &commonv1.EventFilter{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, events[i]); err != nil {
			return SavedEvent{}, fmt.Errorf("%w: event %d of %s: %w", ErrUnreadable, i, row.ID, err)
		}
	}
	return SavedEvent{ID: row.ID, DisplayName: row.DisplayName, Events: events, Version: row.Version, DeleteTime: row.DeleteTime.Time}, nil
}

// writeError is a failed write's error, as the caller is told it.
func writeError(op string, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case !errors.As(err, &pgErr):
	case pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == "saved_events_project_name":
		return ErrNameTaken
	case pgErr.Code == pgerrcode.UntranslatableCharacter:
		// jsonb can't hold a NUL, which event data can carry into a filter's value.
		return &InvalidError{Message: "A filter's value holds a NUL character, which can't be stored. Take it out."}
	}
	return fmt.Errorf("%s saved event: %w", op, err)
}

// recordFailure logs and records an error that a method returns, but not one that only answers the caller.
func recordFailure(ctx context.Context, op string, err error) {
	var invalid *InvalidError
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) || errors.Is(err, ErrLimit) ||
		errors.Is(err, ErrNameTaken) || errors.Is(err, ErrEventName) || errors.As(err, &invalid) {
		return
	}
	slog.ErrorContext(ctx, "saved event "+op+" failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
}
