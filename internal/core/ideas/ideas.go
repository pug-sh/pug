// Package ideas keeps a project's ideas about why people come back or reach a goal, tests them on what people did, tries by
// itself what many of them do, and follows what the project tries. It is the only writer of ideas, idea_searches and idea_tries.
package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"
	"golang.org/x/sync/semaphore"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// MaxPerProject is the most ideas a project has, without the deleted ones.
const MaxPerProject = 50

// maxEventBytes is the most an event takes as JSON, as with goals.
const maxEventBytes = 8 << 10

var (
	ErrNotFound = errors.New("idea not found")
	// ErrLimit is a create in a project that has MaxPerProject ideas.
	ErrLimit = errors.New("project has all the ideas it can have")
)

// InvalidEventError is an event that no idea can have. Message says what to change, for whoever sent it.
type InvalidEventError struct{ Message string }

func (e *InvalidEventError) Error() string { return "invalid idea event: " + e.Message }

// stored is an idea as it is tested.
type stored struct {
	*ideasv1.Idea
	tries  int                // how many ideas there were for the outcome when it was written down, itself included
	tested pgtype.Timestamptz // when its test ran, as the table has it
}

// reader runs a project's ClickHouse query within the limits that every insight query has, as *insights.Executor does.
type reader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// database is a pool, or a transaction that ideas are saved or read in.
type database interface {
	dbwrite.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Service keeps the ideas of projects, and tests them.
type Service struct {
	pg      database
	reads   *dbread.Queries
	writes  *dbwrite.Queries
	ch      reader
	goals   *goals.Service
	testing runs[*ideasv1.Idea] // by the idea
	room    *semaphore.Weighted // for the people that all tests hold in memory
}

// NewService reads from the primary too, so an idea lists as soon as it is written down.
func NewService(pg database, ch reader, goals *goals.Service) *Service {
	return &Service{pg: pg, reads: dbread.New(pg), writes: dbwrite.New(pg), ch: ch, goals: goals, room: semaphore.NewWeighted(mostRead)}
}

// List returns the project's ideas, newest first.
func (s *Service) List(ctx context.Context, projectID string) ([]*ideasv1.Idea, error) {
	return s.list(ctx, projectID, true)
}

// ListWithoutTries is List for whoever doesn't say what the project tries. It reads none of it.
func (s *Service) ListWithoutTries(ctx context.Context, projectID string) ([]*ideasv1.Idea, error) {
	return s.list(ctx, projectID, false)
}

func (s *Service) list(ctx context.Context, projectID string, withTries bool) ([]*ideasv1.Idea, error) {
	saved, err := s.saved(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]*ideasv1.Idea, len(saved))
	var tried []string
	for i, idea := range saved {
		out[i] = idea.Idea
		if withTries {
			tried = append(tried, idea.GetId())
		}
	}
	known, err := s.known(ctx, projectID, tried...)
	if err != nil {
		return nil, err
	}
	for _, idea := range out {
		known.link(idea)
	}
	return out, nil
}

// Create writes an idea down for customerID. When the project has the same one, it returns that. A deleted one comes back as it
// was, but for its name, and so does one that pug tried by itself. It returns ErrLimit when the project has MaxPerProject ideas,
// and an InvalidEventError for an event that can't be stored or is the outcome's too.
func (s *Service) Create(ctx context.Context, projectID, customerID string, event *commonv1.EventFilter, outcome *ideasv1.Outcome) (*ideasv1.Idea, error) {
	if outcome.HasSameDayEvent() && same(event, outcome.GetSameDayEvent().GetEvent()) {
		return nil, &InvalidEventError{Message: "This event is the outcome itself. Pick something that people do before it."}
	}
	eventData, err := encode(event, "event")
	if err != nil {
		return nil, err
	}
	outcomeData, err := encode(outcome, "outcome")
	if err != nil {
		return nil, err
	}
	eventKey, outcomeKey := key(projectID, words(event)), key(projectID, outcomeWords(outcome))
	known, err := s.known(ctx, projectID) // first, so that nothing can fail once the idea is stored
	if err != nil {
		return nil, err
	}
	var idea stored
	store := func(tx pgx.Tx) error {
		reads, writes := s.reads.WithTx(tx), s.writes.WithTx(tx)
		if err := writes.LockProjectForIdeas(ctx, projectID); err != nil {
			return err
		}
		before, err := reads.FindIdea(ctx, dbread.FindIdeaParams{ProjectID: projectID, OutcomeKey: outcomeKey, EventKey: eventKey})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		isNew := err != nil
		if !isNew && !before.DeleteTime.Valid {
			idea, err = decode(before)
			return err
		}
		n, err := reads.CountIdeas(ctx, dbread.CountIdeasParams{ProjectID: projectID, OutcomeKey: outcomeKey})
		if err != nil {
			return err
		}
		if n.Kept >= MaxPerProject {
			return ErrLimit
		}
		if n.Outcome != nil {
			outcomeData = n.Outcome // ideas about the same outcome have equal ones
		}
		var row dbwrite.Idea
		by := postgres.NewText(customerID)
		if isNew {
			row, err = writes.CreateIdea(ctx, dbwrite.CreateIdeaParams{
				ID: xid.New().String(), ProjectID: projectID, Event: eventData, Outcome: outcomeData, EventKey: eventKey, OutcomeKey: outcomeKey,
				TriedCount: int32(n.Tried) + 1, CreatedBy: by,
			})
		} else {
			row, err = writes.RestoreIdea(ctx, dbwrite.RestoreIdeaParams{
				ProjectID: projectID, ID: before.ID, Event: eventData, Outcome: outcomeData, CreatedBy: by,
			})
		}
		if err != nil {
			return err
		}
		idea, err = decode(dbread.Idea(row))
		return err
	}
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		if err := store(tx); err != nil {
			return err
		}
		// In here, so that nothing is stored when they can't be read.
		tries, err := triesOf(ctx, s.reads.WithTx(tx), projectID, idea.GetId())
		known.tries = tries
		return err
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, ErrLimit):
		return nil, err
	case errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UntranslatableCharacter:
		// jsonb can't hold a NUL, which event data can carry into a filter's value.
		return nil, &InvalidEventError{Message: "A filter's value holds a NUL character, which can't be stored. Take it out."}
	case err != nil:
		return nil, broken(ctx, fmt.Errorf("write down an idea in project %s: %w", projectID, err))
	}
	known.link(idea.Idea)
	return idea.Idea, nil
}

// Update names an idea, less the spaces around the name, and "" takes the name away. It returns ErrNotFound when the
// project has no such idea.
func (s *Service) Update(ctx context.Context, projectID, id, displayName string) (*ideasv1.Idea, error) {
	known, err := s.known(ctx, projectID, id) // first, so that nothing can fail once the name is stored
	if err != nil {
		return nil, err
	}
	row, err := s.writes.RenameIdea(ctx, dbwrite.RenameIdeaParams{ProjectID: projectID, ID: id, DisplayName: strings.TrimSpace(displayName)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("rename idea %s: %w", id, err))
	}
	idea, err := decode(dbread.Idea(row))
	if err != nil {
		return nil, broken(ctx, err)
	}
	known.link(idea.Idea)
	return idea.Idea, nil
}

// Delete takes an idea off the list, and what it says out of the table, and ends its try. It returns ErrNotFound when the
// project has no such idea.
func (s *Service) Delete(ctx context.Context, projectID, id string) error {
	var deleted int64
	err := pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		writes := s.writes.WithTx(tx)
		// Or a try that somebody begins at the same moment would go on without its idea.
		if err := writes.LockProjectForIdeas(ctx, projectID); err != nil {
			return err
		}
		var err error
		deleted, err = writes.DeleteIdea(ctx, dbwrite.DeleteIdeaParams{ProjectID: projectID, ID: id})
		return err
	})
	if err != nil {
		return broken(ctx, fmt.Errorf("delete idea %s: %w", id, err))
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

// saved returns the project's ideas as they are tested, newest first. One about an outcome that this version doesn't know
// is left out, as after a rollback past a newer one.
func (s *Service) saved(ctx context.Context, projectID string) ([]stored, error) {
	rows, err := s.reads.ListIdeas(ctx, projectID)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("list the ideas of project %s: %w", projectID, err))
	}
	var out []stored
	for _, row := range rows {
		idea, err := decode(row)
		if err != nil {
			return nil, broken(ctx, err)
		}
		if idea.GetOutcome().HasKind() {
			out = append(out, idea)
		}
	}
	return out, nil
}

// one returns one of the project's ideas as it is tested, and ErrNotFound when saved doesn't have it.
func (s *Service) one(ctx context.Context, projectID, id string) (stored, error) {
	row, err := s.reads.GetIdea(ctx, dbread.GetIdeaParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return stored{}, ErrNotFound
	}
	if err != nil {
		return stored{}, broken(ctx, fmt.Errorf("read idea %s: %w", id, err))
	}
	idea, err := decode(row)
	if err != nil {
		return stored{}, broken(ctx, err)
	}
	if !idea.GetOutcome().HasKind() {
		return stored{}, ErrNotFound
	}
	return idea, nil
}

// encode is an idea's event or outcome as stored. part names it in an error.
func encode(m proto.Message, part string) ([]byte, error) {
	data, err := protojson.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode an idea's %s: %w", part, err)
	}
	if len(data) > maxEventBytes {
		return nil, &InvalidEventError{Message: "The " + part + "'s filters are too long. Keep them under 8 KiB, with fewer or shorter values."}
	}
	return data, nil
}

// decode drops the fields it doesn't know, so a server rolled back past a newer one still lists the newer one's ideas.
func decode(row dbread.Idea) (stored, error) {
	idea := ideasv1.Idea_builder{
		Id: &row.ID, DisplayName: &row.DisplayName, Event: &commonv1.EventFilter{}, Outcome: &ideasv1.Outcome{},
		CreateTime: timestamppb.New(row.CreateTime.Time),
	}.Build()
	known := protojson.UnmarshalOptions{DiscardUnknown: true}
	err := errors.Join(known.Unmarshal(row.Event, idea.GetEvent()), known.Unmarshal(row.Outcome, idea.GetOutcome()))
	if row.Test != nil {
		idea.SetTest(&ideasv1.IdeaTest{})
		err = errors.Join(err, known.Unmarshal(row.Test, idea.GetTest()))
	}
	if err != nil {
		return stored{}, fmt.Errorf("decode idea %s: %w", row.ID, err)
	}
	return stored{Idea: idea, tries: int(row.TriedCount), tested: row.TestTime}, nil
}

// broken logs and records an error that isn't the caller's to change, and returns it.
func broken(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "ideas failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
