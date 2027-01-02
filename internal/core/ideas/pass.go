package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// lastStart is how long before its deadline a pass still starts a test or a search, which can take several queries.
const lastStart = 10 * time.Minute

// alike are ideas of a project about one outcome that one query can hold. They are tested together, and either all of them
// were tried in vain or none was. One that can't be read is alone, and its trial has the err from the start.
type alike struct {
	projectID string
	timezone  string    // the project's, as the pass listed it
	now       time.Time // by the project's clock
	trials    []*trial
}

// Pass tests the ideas of every live project, each once a day: in the first pass after its project's midnight, since nobody new
// counts before the next one. The longest untested come first, and those that a pass has tried in vain after all others. What
// it can't start 10 minutes before ctx's deadline waits for the next pass.
//
// It returns an error when not one idea could be tested, unless their projects were only too big for a query. works says
// whether the job is known to work after this pass: it tested an idea, or there was none to test, not even one that was tried
// in vain earlier that day.
func (s *Service) Pass(ctx context.Context, now time.Time) (works bool, err error) {
	due, inVain, err := s.due(ctx, now)
	if err != nil {
		return false, err
	}
	var n tally
	for _, batch := range due {
		if isLate(ctx) {
			n.left += len(batch.trials)
			continue
		}
		s.attempt(ctx, batch)
		errs := make([]error, len(batch.trials))
		for i, t := range batch.trials {
			errs[i] = t.err
		}
		if stop := stoppedBy(ctx, errs...); stop != nil {
			return false, stop
		}
		for _, err := range errs {
			n.add(err)
		}
	}
	slog.InfoContext(ctx, "tested ideas", slog.Int("tested", n.worked), slog.Int("failed", n.failed), slog.Int("left", n.left))
	if n.worked == 0 && n.failed > n.tooBig {
		return false, broken(ctx, fmt.Errorf("none of %d ideas could be tested", n.failed))
	}
	return n.worked > 0 || len(due)+inVain == 0, nil
}

// tally is how the tests or the searches of a pass went. failed has those that were too big too.
type tally struct{ worked, failed, tooBig, left int }

func (n *tally) add(err error) {
	switch {
	case err == nil:
		n.worked++
	case errors.Is(err, ErrNotFound): // deleted meanwhile
	case isTooBig(err):
		n.tooBig++
		n.failed++
	default:
		n.failed++
	}
}

// isLate is whether a pass has too little time left to start anything.
func isLate(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < lastStart
}

// stoppedBy is the error of a pass that was stopped while it did something that returned errs, and nil while it wasn't.
func stoppedBy(ctx context.Context, errs ...error) error {
	stop := ctx.Err()
	if stop == nil {
		return nil
	}
	err := fmt.Errorf("the pass was stopped: %w", stop)
	if slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, stop) }) {
		return err // what met the stop has recorded it
	}
	return broken(ctx, err)
}

// isTooBig is whether a test failed because its project has too much for a query. A ClickHouse that doesn't answer in time is
// an *insights.LimitError too, but no matter of the project's.
func isTooBig(err error) bool {
	limit, ok := errors.AsType[*insights.LimitError](err)
	return ok && (limit.Reason == commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW ||
		limit.Reason == commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY)
}

// attempt marks the ideas of a batch and then tests them. A stored test takes the mark away, so it stays on an idea that can't
// be tested, also when that brings the whole pass down, and the next one tries it last. Those that get no mark aren't to be
// tested in this pass any more, and leave the batch.
func (s *Service) attempt(ctx context.Context, batch *alike) {
	ids := make([]string, len(batch.trials))
	for i, t := range batch.trials {
		ids[i] = t.GetId()
	}
	marked, err := s.writes.MarkIdeasAttempted(ctx, dbwrite.MarkIdeasAttemptedParams{
		ProjectID: batch.projectID, Ids: ids, AttemptTime: postgres.NewTimestamptz(batch.now),
		ReportingTimezone: batch.timezone, Midnight: postgres.NewTimestamptz(midnight(batch.now, 0)),
	})
	if err != nil {
		err = broken(ctx, fmt.Errorf("mark the ideas to test next: %w", err))
		for _, t := range batch.trials {
			t.err = err
		}
		return
	}
	batch.trials = slices.DeleteFunc(batch.trials, func(t *trial) bool { return !slices.Contains(marked, t.GetId()) })
	if len(batch.trials) > 0 && batch.trials[0].err == nil {
		s.testAlike(ctx, batch.projectID, batch.trials, batch.now)
	}
}

// due returns the ideas of live projects that were neither tested nor tried in vain since their project's midnight, in batches
// that have their turn in this order, and how many were tried in vain since then.
func (s *Service) due(ctx context.Context, now time.Time) (out []*alike, inVain int, err error) {
	rows, err := s.reads.ListIdeasToTest(ctx)
	if err != nil {
		return nil, 0, broken(ctx, fmt.Errorf("list the ideas to test: %w", err))
	}
	type key struct {
		project, outcome string
		inVain           bool
	}
	var groups []*alike // each with all ideas of its key, in the order of their turns
	byKey := map[key]*alike{}
	projects := map[string]alike{} // each a group with no ideas yet
	for _, r := range rows {
		row := r.Idea
		group, known := projects[row.ProjectID]
		if !known {
			group = alike{projectID: row.ProjectID, timezone: r.ReportingTimezone, now: byClock(ctx, row.ProjectID, r.ReportingTimezone, now)}
			projects[row.ProjectID] = group
		}
		since := midnight(group.now, 0)
		switch {
		case row.AttemptTime.Valid && !row.AttemptTime.Time.Before(since):
			inVain++
			continue
		case row.TestTime.Valid && !row.TestTime.Time.Before(since):
			continue
		}
		idea, err := decode(row)
		if err != nil {
			group.trials = []*trial{{Idea: ideasv1.Idea_builder{Id: &row.ID}.Build(), err: broken(ctx, err)}}
			groups = append(groups, &group)
			continue
		}
		if !idea.GetOutcome().HasKind() {
			continue // about an outcome that only a newer version knows
		}
		k := key{row.ProjectID, string(row.OutcomeKey), row.AttemptTime.Valid}
		if byKey[k] == nil {
			byKey[k] = &group
			groups = append(groups, &group)
		}
		byKey[k].trials = append(byKey[k].trials, &trial{stored: idea})
	}
	for _, group := range groups {
		for _, trials := range batches(group.projectID, group.trials) {
			batch := *group
			batch.trials = trials
			out = append(out, &batch)
		}
	}
	return out, inVain, nil
}
