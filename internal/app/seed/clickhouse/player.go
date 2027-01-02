package seed

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdeps "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// insertHolds is how much of a script one insert holds at most.
const insertHolds = 6 * time.Hour

// Player writes a script to ClickHouse, each event once, as long as nobody else writes it at the same time. After an error it is of no
// more use, since it can't know what of its last insert is stored. A new one finds out. It isn't safe for concurrent use.
type Player struct {
	ch        driver.Conn
	projectID string
	stream    *Stream
	at        time.Time
	stored    map[string]bool // the ids of what was there from at on, before the first insert
}

// NewPlayer returns a player that goes on at at. Everything before it has to be stored, and what is there after it, of an insert that
// failed halfway, is left out. An insert that is still on its way would be missed.
func NewPlayer(ctx context.Context, ch driver.Conn, s *Script, at time.Time) (*Player, error) {
	query, args, err := chq.NewQuery().
		Select("groupArray(toString(event_id))").
		From("events").
		Where(chq.Eq("project_id", s.ProjectID), chq.Gte("occur_time", at)).
		Build()
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := ch.QueryRow(ctx, query, args...).Scan(&ids); err != nil {
		return nil, fmt.Errorf("read which of the demo's events are stored: %w", err)
	}
	stream, err := s.From(at)
	if err != nil {
		return nil, fmt.Errorf("begin the demo's script at %s: %w", at.Format(time.RFC3339), err)
	}
	p := &Player{ch: ch, projectID: s.ProjectID, stream: stream, at: at, stored: make(map[string]bool, len(ids))}
	for _, id := range ids {
		p.stored[id] = true
	}
	return p, nil
}

// At returns the time that p has got to. Everything before it is stored.
func (p *Player) At() time.Time { return p.at }

// Step writes what happens next, at most six hours of it and nothing from until on.
func (p *Player) Step(ctx context.Context, until time.Time) error {
	if !p.at.Before(until) {
		return nil
	}
	if most := p.at.Add(insertHolds); most.Before(until) {
		until = most
	}
	part := p.stream.Until(until)
	events := slices.DeleteFunc(part.Events, func(e LiveEvent) bool { return p.stored[e.EventID] })
	if err := p.insertProfiles(ctx, part.Profiles); err != nil {
		return err
	}
	if err := p.insertEvents(ctx, events); err != nil {
		return err
	}
	p.at = until
	return nil
}

func (p *Player) insertProfiles(ctx context.Context, profiles []LiveProfile) error {
	return insert(ctx, p.ch, chq.ProfilesInsertStmt, profiles, func(profile LiveProfile) ([]any, error) {
		return profileArgs(p.projectID, profile)
	})
}

func (p *Player) insertEvents(ctx context.Context, events []LiveEvent) error {
	return insert(ctx, p.ch, chq.EventsInsertStmt, events, func(e LiveEvent) ([]any, error) {
		return liveEventArgs(ctx, p.projectID, e), nil
	})
}

// insert stores rows in one insert. It isn't an async one, which ClickHouse would put together with others' inserts, so that one's
// failure is everybody's.
func insert[T any](ctx context.Context, ch driver.Conn, stmt string, rows []T, args func(T) ([]any, error)) error {
	if len(rows) == 0 {
		return nil
	}
	settings := chdeps.WithTimeLimit(ctx, clickhouse.Settings{"async_insert": 0})
	batch, err := ch.PrepareBatch(clickhouse.Context(ctx, clickhouse.WithSettings(settings)), stmt)
	if err != nil {
		return fmt.Errorf("prepare an insert of the demo's: %w", err)
	}
	defer chdeps.AbortUnsent(ctx, batch)
	for _, row := range rows {
		values, err := args(row)
		if err != nil {
			return err
		}
		if err := batch.Append(values...); err != nil {
			return fmt.Errorf("add to an insert of the demo's: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send an insert of the demo's: %w", err)
	}
	return nil
}
