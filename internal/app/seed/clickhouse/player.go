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

// insertHolds is how much of a script one insert holds at most. ClickHouse can have stored a part of one that failed, so whoever goes on
// looks that far back.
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

// NewPlayer returns a player that goes on where the script's stored events end. Those after now don't count: they are from a clock that
// was wrong.
func NewPlayer(ctx context.Context, ch driver.Conn, s *Script, now time.Time) (*Player, error) {
	var newest time.Time // 1970 without events
	if err := scanScripted(ctx, ch, s.ProjectID, "max(occur_time)", chq.Lte("occur_time", now), &newest); err != nil {
		return nil, fmt.Errorf("find the demo's newest event: %w", err)
	}
	at := s.Start
	if back := newest.UTC().Add(-insertHolds); back.After(at) {
		at = back
	}
	stream, err := s.From(at)
	if err != nil {
		return nil, fmt.Errorf("begin the demo's script at %s: %w", at.Format(time.RFC3339), err)
	}
	return &Player{ch: ch, projectID: s.ProjectID, stream: stream, at: at}, nil
}

// FirstEvent returns the time of the first event that a script wrote to a project, or the zero time if none did.
func FirstEvent(ctx context.Context, ch driver.Conn, projectID string) (time.Time, error) {
	var (
		first time.Time
		n     uint64
	)
	if err := scanScripted(ctx, ch, projectID, "min(occur_time), count()", chq.Condition{}, &first, &n); err != nil {
		return time.Time{}, fmt.Errorf("find the demo's first event: %w", err)
	}
	if n == 0 {
		return time.Time{}, nil
	}
	return first, nil
}

// scanScripted reads aggregates of the events that a script wrote to a project and that cond holds for. Their ids are UUIDs of version 5,
// which no SDK makes.
func scanScripted(ctx context.Context, ch driver.Conn, projectID, aggregates string, cond chq.Condition, dest ...any) error {
	query, args, err := chq.NewQuery().
		Select(aggregates).
		From("events").
		Where(chq.Eq("project_id", projectID), chq.RawCond("substring(toString(event_id), 15, 1) = '5'"), cond).
		Build()
	if err != nil {
		return err
	}
	return ch.QueryRow(ctx, query, args...).Scan(dest...)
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
	if p.stored == nil {
		// Not before now, since the last insert of a player that lost its place can still have been on its way.
		if err := p.readStored(ctx); err != nil {
			return err
		}
	}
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

func (p *Player) readStored(ctx context.Context) error {
	var ids []string
	if err := scanScripted(ctx, p.ch, p.projectID, "groupArray(toString(event_id))", chq.Gte("occur_time", p.at), &ids); err != nil {
		return fmt.Errorf("read which of the demo's events are stored: %w", err)
	}
	p.stored = make(map[string]bool, len(ids))
	for _, id := range ids {
		p.stored[id] = true
	}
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
	batch, err := ch.PrepareBatch(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"async_insert": 0})), stmt)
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
