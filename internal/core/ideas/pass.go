package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// lastStart is how long before its deadline a pass still starts a test, which can take several queries.
const lastStart = 10 * time.Minute

// alike are a project's ideas about one outcome, which are tested together: either ones that were tried in vain, or others.
type alike struct {
	projectID string
	trials    []*trial
}

// Pass tests the ideas of every live project, the longest untested first. Those that a pass has tried in vain come after all
// others. Ideas tested since midnight UTC are left out, since nobody new counts before the next one. What it can't start 10
// minutes before ctx's deadline waits for the next pass. It returns an error when not one idea could be tested.
func (s *Service) Pass(ctx context.Context, now time.Time) error {
	midnight := now.UTC().Truncate(day)
	due, failed, err := s.due(ctx, midnight)
	if err != nil {
		return err
	}
	var tested, left int
	for _, set := range due {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < lastStart {
			left += len(set.trials)
			continue
		}
		s.attempt(ctx, set, midnight, now)
		if err := ctx.Err(); err != nil {
			return broken(ctx, fmt.Errorf("the pass was stopped: %w", err))
		}
		for _, t := range set.trials {
			switch {
			case t.err == nil:
				tested++
			case !errors.Is(t.err, ErrNotFound): // or it was deleted meanwhile
				failed++
			}
		}
	}
	slog.InfoContext(ctx, "tested ideas", slog.Int("tested", tested), slog.Int("failed", failed), slog.Int("left", left))
	if tested == 0 && failed > 0 {
		return broken(ctx, fmt.Errorf("none of %d ideas could be tested", failed))
	}
	return nil
}

// attempt marks the ideas of a set and then tests them. A stored test takes the mark away, so it stays on an idea that can't
// be tested, also when that brings the whole pass down, and the next one tries it last.
func (s *Service) attempt(ctx context.Context, set *alike, midnight, now time.Time) {
	ids := make([]string, len(set.trials))
	for i, t := range set.trials {
		ids[i] = t.GetId()
	}
	if err := s.writes.MarkIdeasAttempted(ctx, dbwrite.MarkIdeasAttemptedParams{
		ProjectID: set.projectID, Ids: ids, AttemptTime: postgres.NewTimestamptz(now), Midnight: postgres.NewTimestamptz(midnight),
	}); err != nil {
		err = broken(ctx, fmt.Errorf("mark the ideas to test next: %w", err))
		for _, t := range set.trials {
			t.err = err
		}
		return
	}
	s.testAlike(ctx, set.projectID, set.trials, now)
}

// due returns the ideas of live projects that weren't tested since, in the order in which they have their turn, and how many
// of them can't be read.
func (s *Service) due(ctx context.Context, since time.Time) (sets []*alike, unreadable int, err error) {
	rows, err := s.reads.ListIdeasToTest(ctx, postgres.NewTimestamptz(since))
	if err != nil {
		return nil, 0, broken(ctx, fmt.Errorf("list the ideas to test: %w", err))
	}
	type key struct {
		outcome string // has the project in it
		inVain  bool
	}
	byKey := map[key]*alike{}
	for _, row := range rows {
		idea, err := decode(row)
		if err != nil {
			_ = broken(ctx, err) // the others can still be tested
			unreadable++
			continue
		}
		if !idea.GetOutcome().HasKind() {
			continue // about an outcome that only a newer version knows
		}
		k := key{outcome: string(row.OutcomeKey), inVain: row.AttemptTime.Valid}
		set := byKey[k]
		if set == nil {
			set = &alike{projectID: row.ProjectID}
			byKey[k] = set
			sets = append(sets, set)
		}
		set.trials = append(set.trials, &trial{stored: idea})
	}
	return sets, unreadable, nil
}
