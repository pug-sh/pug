package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/deps/postgres"
)

// lastStart is how long before its deadline a pass still starts a test, which can take several queries.
const lastStart = 10 * time.Minute

// alike are a project's ideas about one outcome, which are tested together.
type alike struct {
	projectID string
	trials    []*trial
}

// Pass tests the ideas of every live project, the longest untested first. Those tested since midnight UTC are left out, since
// nobody new counts before the next one. What it can't start 10 minutes before ctx's deadline waits for the next pass. It
// returns an error when not one idea could be tested.
func (s *Service) Pass(ctx context.Context, now time.Time) error {
	due, err := s.due(ctx, now.UTC().Truncate(day))
	if err != nil {
		return err
	}
	var tested, failed, left int
	for _, set := range due {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < lastStart {
			left += len(set.trials)
			continue
		}
		s.testAlike(ctx, set.projectID, set.trials, now)
		if err := ctx.Err(); err != nil {
			return err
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
		return fmt.Errorf("none of %d ideas could be tested", failed)
	}
	return nil
}

// due returns the ideas of live projects that weren't tested since, the longest untested first.
func (s *Service) due(ctx context.Context, since time.Time) ([]*alike, error) {
	rows, err := s.reads.ListIdeasToTest(ctx, postgres.NewTimestamptz(since))
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("list the ideas to test: %w", err))
	}
	var out []*alike
	byOutcome := map[string]*alike{} // by its key, which has the project in it
	for _, row := range rows {
		idea, err := decode(row)
		if err != nil {
			_ = broken(ctx, err) // the others can still be tested
			continue
		}
		if !idea.GetOutcome().HasKind() {
			continue // about an outcome that only a newer version knows
		}
		set := byOutcome[string(row.OutcomeKey)]
		if set == nil {
			set = &alike{projectID: row.ProjectID}
			byOutcome[string(row.OutcomeKey)] = set
			out = append(out, set)
		}
		set.trials = append(set.trials, &trial{stored: idea})
	}
	return out, nil
}
