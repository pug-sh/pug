// Package goals keeps what a project wants its visitors to do, such as a sign-up or a visit to a page.
package goals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// MaxPerProject is the most goals a project has.
const MaxPerProject = 3

// maxEventBytes is the most a goal's event takes as JSON. ClickHouse refuses a query of over 256 KiB, and one query
// counts all of a project's goals.
const maxEventBytes = 8 << 10

var (
	ErrNotFound = errors.New("goal not found")
	// ErrChanged is a write at a version the goal is no longer at.
	ErrChanged = errors.New("goal changed since it was read")
	// ErrLimit is a create in a project that has MaxPerProject goals.
	ErrLimit = errors.New("project has all the goals it can have")
	// ErrNameTaken is a name that another of the project's goals has.
	ErrNameTaken = errors.New("another goal has the name")
)

// InvalidEventError is an event that can't be stored as a goal. Message says what to change, for whoever sent it.
type InvalidEventError struct{ Message string }

func (e *InvalidEventError) Error() string { return "invalid goal event: " + e.Message }

// Goal is something a project wants its visitors to do.
type Goal struct {
	ID, DisplayName string
	Event           *commonv1.EventFilter
	Version         int64 // counts the writes to it, from 1
}

// Etag is the goal's version as clients see it.
func (g Goal) Etag() string { return strconv.FormatInt(g.Version, 10) }

// reader runs a project's ClickHouse query within the limits that every insight query has, as *insights.Executor does.
type reader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// database is a pool, or a transaction that a goal is saved in.
type database interface {
	dbwrite.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Service stores the goals of projects, and counts them.
type Service struct {
	pg    database
	read  *dbread.Queries
	write *dbwrite.Queries
	ch    reader
}

// NewService reads from the primary too, so a goal lists as soon as it is saved. A caller that counts nothing passes a
// nil ch.
func NewService(pg database, ch reader) *Service {
	return &Service{pg: pg, read: dbread.New(pg), write: dbwrite.New(pg), ch: ch}
}

// List returns the project's goals, in the order they were added.
func (s *Service) List(ctx context.Context, projectID string) (_ []Goal, err error) {
	defer func() { recordFailure(ctx, "list", err) }()
	rows, err := s.read.ListGoals(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list the goals of project %s: %w", projectID, err)
	}
	goals := make([]Goal, len(rows))
	for i, row := range rows {
		if goals[i], err = decode(row); err != nil {
			return nil, err
		}
	}
	return goals, nil
}

// Create saves a goal under displayName, less the spaces around it. It returns ErrNameTaken when the project has a goal
// of that name, though it has no room for another either, so a create sent twice says that the first one worked. It
// returns ErrLimit when the project has MaxPerProject goals, and an InvalidEventError for an event it can't store.
func (s *Service) Create(ctx context.Context, projectID, displayName string, event *commonv1.EventFilter) (_ Goal, err error) {
	defer func() { recordFailure(ctx, "create", err) }()
	displayName = strings.TrimSpace(displayName)
	data, err := encode(event)
	if err != nil {
		return Goal{}, err
	}
	var row dbwrite.Goal
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		write := s.write.WithTx(tx)
		if err := write.LockProjectForGoals(ctx, projectID); err != nil {
			return err
		}
		saved, err := s.read.WithTx(tx).ListGoals(ctx, projectID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(saved, func(g dbread.Goal) bool { return g.DisplayName == displayName }) {
			return ErrNameTaken
		}
		if len(saved) >= MaxPerProject {
			return ErrLimit
		}
		row, err = write.CreateGoal(ctx, dbwrite.CreateGoalParams{
			ID: xid.New().String(), ProjectID: projectID, DisplayName: displayName, Event: data,
		})
		return err
	})
	if err != nil {
		return Goal{}, writeError("create", err)
	}
	return decode(dbread.Goal(row))
}

// Update replaces a goal's name, less the spaces around it, unless displayName is "", and its event unless event is nil.
// It returns ErrChanged when the goal is no longer at version, ErrNotFound when the project has no such goal,
// ErrNameTaken for a name that another of its goals has, and an InvalidEventError for an event it can't store.
func (s *Service) Update(ctx context.Context, projectID, id string, version int64, displayName string, event *commonv1.EventFilter) (_ Goal, err error) {
	defer func() { recordFailure(ctx, "update", err) }()
	var data []byte
	if event != nil {
		if data, err = encode(event); err != nil {
			return Goal{}, err
		}
	}
	row, err := s.write.UpdateGoal(ctx, dbwrite.UpdateGoalParams{
		DisplayName: strings.TrimSpace(displayName), SetEvent: event != nil, Event: data, ProjectID: projectID, ID: id, Version: version,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Goal{}, s.notAt(ctx, projectID, id)
	}
	if err != nil {
		return Goal{}, writeError("update", err)
	}
	return decode(dbread.Goal(row))
}

// Delete removes a goal. It returns ErrChanged when the goal is no longer at version, and ErrNotFound when the project
// has no such goal.
func (s *Service) Delete(ctx context.Context, projectID, id string, version int64) (err error) {
	defer func() { recordFailure(ctx, "delete", err) }()
	deleted, err := s.write.DeleteGoal(ctx, dbwrite.DeleteGoalParams{ProjectID: projectID, ID: id, Version: version})
	if err != nil {
		return writeError("delete", err)
	}
	if deleted == 0 {
		return s.notAt(ctx, projectID, id)
	}
	return nil
}

// notAt says why a write at a version found no goal: ErrChanged when the project has the goal, else ErrNotFound.
func (s *Service) notAt(ctx context.Context, projectID, id string) error {
	exists, err := s.read.GoalExists(ctx, dbread.GoalExistsParams{ProjectID: projectID, ID: id})
	if err != nil {
		return fmt.Errorf("look for the goal: %w", err)
	}
	if exists {
		return ErrChanged
	}
	return ErrNotFound
}

// encode is an event as stored.
func encode(event *commonv1.EventFilter) ([]byte, error) {
	data, err := protojson.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("encode a goal's event: %w", err)
	}
	if len(data) > maxEventBytes {
		return nil, &InvalidEventError{Message: "The event's filters are too long. Keep them under 8 KiB, with fewer or shorter values."}
	}
	return data, nil
}

// decode drops the fields of an event that it doesn't know, so a server rolled back past a newer one still lists the
// newer one's goals.
func decode(row dbread.Goal) (Goal, error) {
	event := &commonv1.EventFilter{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Event, event); err != nil {
		return Goal{}, fmt.Errorf("decode the event of goal %s: %w", row.ID, err)
	}
	return Goal{ID: row.ID, DisplayName: row.DisplayName, Event: event, Version: row.Version}, nil
}

// writeError is a failed write's error, as the caller is told it.
func writeError(op string, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case !errors.As(err, &pgErr):
	case pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == "goals_project_name":
		return ErrNameTaken
	case pgErr.Code == pgerrcode.UntranslatableCharacter:
		// jsonb can't hold a NUL, which event data can carry into a filter's value.
		return &InvalidEventError{Message: "A filter's value holds a NUL character, which can't be stored. Take it out."}
	}
	return fmt.Errorf("%s goal: %w", op, err)
}

// recordFailure logs and records an error that a method returns, but not one that only answers the caller.
func recordFailure(ctx context.Context, op string, err error) {
	var invalid *InvalidEventError
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) || errors.Is(err, ErrLimit) ||
		errors.Is(err, ErrNameTaken) || errors.As(err, &invalid) {
		return
	}
	slog.ErrorContext(ctx, "goal "+op+" failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
}
