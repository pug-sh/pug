package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// lastStart is how long before its deadline a pass still starts a test, which can take several queries.
const lastStart = 10 * time.Minute

// alike are ideas of a project about one outcome that one query can hold. They are tested together, and either all of them
// were tried in vain or none was.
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
	for _, batch := range due {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < lastStart {
			left += len(batch.trials)
			continue
		}
		s.attempt(ctx, batch, midnight, now)
		if stop := ctx.Err(); stop != nil {
			err := fmt.Errorf("the pass was stopped: %w", stop)
			if slices.ContainsFunc(batch.trials, func(t *trial) bool { return errors.Is(t.err, stop) }) {
				return err // what met the stop has recorded it
			}
			return broken(ctx, err)
		}
		for _, t := range batch.trials {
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

// attempt marks the ideas of a batch and then tests them. A stored test takes the mark away, so it stays on an idea that can't
// be tested, also when that brings the whole pass down, and the next one tries it last. Those that get no mark are no longer
// to be tested, and leave the batch.
func (s *Service) attempt(ctx context.Context, batch *alike, midnight, now time.Time) {
	ids := make([]string, len(batch.trials))
	for i, t := range batch.trials {
		ids[i] = t.GetId()
	}
	marked, err := s.writes.MarkIdeasAttempted(ctx, dbwrite.MarkIdeasAttemptedParams{
		ProjectID: batch.projectID, Ids: ids, AttemptTime: postgres.NewTimestamptz(now), Midnight: postgres.NewTimestamptz(midnight),
	})
	if err != nil {
		err = broken(ctx, fmt.Errorf("mark the ideas to test next: %w", err))
		for _, t := range batch.trials {
			t.err = err
		}
		return
	}
	batch.trials = slices.DeleteFunc(batch.trials, func(t *trial) bool { return !slices.Contains(marked, t.GetId()) })
	if len(batch.trials) > 0 {
		s.testAlike(ctx, batch.projectID, batch.trials, now)
	}
}

// due returns the ideas of live projects that weren't tested since, in batches that have their turn in this order, and how
// many of them can't be read.
func (s *Service) due(ctx context.Context, since time.Time) (out []*alike, unreadable int, err error) {
	rows, err := s.reads.ListIdeasToTest(ctx, postgres.NewTimestamptz(since))
	if err != nil {
		return nil, 0, broken(ctx, fmt.Errorf("list the ideas to test: %w", err))
	}
	type key struct {
		project, outcome string
		inVain           bool
	}
	var keys []key
	byKey := map[key][]stored{}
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
		k := key{row.ProjectID, string(row.OutcomeKey), row.AttemptTime.Valid}
		if byKey[k] == nil {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], idea)
	}
	for _, k := range keys {
		for _, ideas := range batches(k.project, byKey[k]) {
			batch := &alike{projectID: k.project}
			for _, idea := range ideas {
				batch.trials = append(batch.trials, &trial{stored: idea})
			}
			out = append(out, batch)
		}
	}
	return out, unreadable, nil
}
