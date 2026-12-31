// Package tiles keeps the stored answers of slow dashboard tiles recent, for `pug cron tiles`.
package tiles

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

const (
	maxWarm   = 50              // the most questions of a project kept warm
	morning   = 6 * time.Hour   // a day's first runs are spread over this much of it
	startFor  = 2 * time.Minute // how long a pass starts queries for
	queryFor  = 2 * time.Minute // the longest a query may take
	restTimes = 3               // the rest after a query is this many times as long as it took
	failRest  = time.Minute     // the least rest after a failed query, so that a few bad seconds don't fail all that are due
	coreShare = 4               // a query runs on one in this many of ClickHouse's cores
)

// insightsService is *coreinsights.Service.
type insightsService interface {
	Cores(ctx context.Context) (int, error)
	Refresh(ctx context.Context, projectID string, req *insightsv1.QueryRequest, threads int, now time.Time) (coreinsights.Outcome, time.Duration, error)
}

type Service struct {
	read        *dbread.Queries
	insights    insightsService
	savedEvents coreinsights.SavedEvents
	store       *tilecache.Store

	// A test brings its own clock.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// NewService reads through the writer pool, where a tile saved just now is sure to be.
func NewService(pgW *pgxpool.Pool, insights insightsService, savedEvents coreinsights.SavedEvents, store *tilecache.Store) *Service {
	return &Service{read: dbread.New(pgW), insights: insights, savedEvents: savedEvents, store: store, now: time.Now, sleep: sleep}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Pass runs the questions that are due, one at a time across all projects, until two minutes
// are up. The rest after each query holds for the next pass too. It returns an error when
// Redis, Postgres or ClickHouse can't be reached, or when every query failed.
func (s *Service) Pass(ctx context.Context) error {
	start := s.now()
	questions, err := s.warm(ctx, start)
	if err != nil {
		return err
	}
	for id, qs := range questions {
		if questions[id], err = s.due(ctx, qs, start); err != nil {
			return err
		}
	}
	last, rested, err := s.store.Resting(ctx)
	if err != nil {
		return err
	}
	due := inTurns(questions, last)
	if len(due) == 0 {
		return nil
	}

	outcomes := map[coreinsights.Outcome]int{}
	unreached, err := s.run(ctx, due, rested, start.Add(startFor), outcomes)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "refreshed dashboard tiles",
		slog.Int("due", len(due)),
		slog.Int("refreshed", outcomes[coreinsights.OutcomeStored]),
		slog.Int("now_fast", outcomes[coreinsights.OutcomeFast]),
		slog.Int("too_big", outcomes[coreinsights.OutcomeTooBig]),
		slog.Int("already_running", outcomes[coreinsights.OutcomeBusy]),
		slog.Int("failed", outcomes[coreinsights.OutcomeFailed]),
		slog.Int("cut_off", outcomes[coreinsights.OutcomeCutOff]),
		slog.Int("erased", outcomes[coreinsights.OutcomeErased]),
		slog.Int("unreached", unreached))

	failed := outcomes[coreinsights.OutcomeFailed]
	delete(outcomes, coreinsights.OutcomeBusy) // nothing ran
	if failed > 0 && len(outcomes) == 1 {
		return fmt.Errorf("every query failed, %d of them", failed)
	}
	return nil
}

// due returns those of questions that are due at now.
func (s *Service) due(ctx context.Context, questions []question, now time.Time) ([]question, error) {
	stored := make([]tilecache.Question, len(questions))
	for i, q := range questions {
		stored[i] = q.stored(now)
	}
	seen, err := s.store.Seen(ctx, stored)
	if err != nil {
		return nil, err
	}
	var out []question
	for i, q := range questions {
		if q.due(seen[i], now) {
			out = append(out, q)
		}
	}
	return out, nil
}

// run asks questions in order, and counts what came of them in outcomes. The first one waits
// for the last pass's rest, until rested. None starts after stop: run returns how many it
// didn't reach.
func (s *Service) run(ctx context.Context, questions []question, rested, stop time.Time, outcomes map[coreinsights.Outcome]int) (unreached int, err error) {
	cores, err := s.insights.Cores(ctx)
	if err != nil {
		return 0, err
	}
	threads := max(1, cores/coreShare)
	for i, q := range questions {
		if rested.After(stop) || s.now().After(stop) {
			return len(questions) - i, nil
		}
		if err := s.sleep(ctx, rested.Sub(s.now())); err != nil {
			return 0, err
		}
		now := s.now()
		// A viewer may have refreshed it since the pass began.
		due, err := s.due(ctx, []question{q}, now)
		if err != nil {
			return 0, err
		}
		if len(due) == 0 {
			continue
		}

		queryCtx, cancel := context.WithTimeout(ctx, queryFor)
		outcome, took, err := s.insights.Refresh(queryCtx, q.projectID, q.request(now), threads, now)
		cancel()
		if err != nil {
			return 0, err
		}
		outcomes[outcome]++
		if outcome == coreinsights.OutcomeBusy {
			continue
		}
		rest := restTimes * took
		if outcome == coreinsights.OutcomeFailed {
			rest = max(rest, failRest)
		}
		rested = s.now().Add(rest)
		// Also when this pass is being stopped, so that the next one rests.
		if err := s.store.Rest(context.WithoutCancel(ctx), q.projectID, rested); err != nil {
			return 0, err
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		switch outcome {
		case coreinsights.OutcomeFailed, coreinsights.OutcomeCutOff:
			err = s.leave(ctx, q, took)
		case coreinsights.OutcomeFast, coreinsights.OutcomeTooBig:
			// Refresh took its window off the list by the name it has today. On a chart by week or
			// month q can be listed under another.
			err = s.store.Remove(ctx, q.projectID, q.Entry)
		case coreinsights.OutcomeStored, coreinsights.OutcomeBusy, coreinsights.OutcomeErased:
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// leave leaves a question that failed, or took over two minutes, to viewers until its
// project's next day.
func (s *Service) leave(ctx context.Context, q question, took time.Duration) error {
	// The question isn't at fault when ClickHouse is down.
	if _, err := s.insights.Cores(ctx); err != nil {
		return err
	}
	slog.WarnContext(ctx, "leaving a tile to viewers until tomorrow: its query failed or took over two minutes",
		slog.String("project_id", q.projectID), slog.String("tile_id", q.tileID),
		slog.String("range", q.Range.String()), slog.String("granularity", q.Granularity.String()), slog.Duration("took", took))
	now := s.now()
	return s.store.Leave(ctx, q.stored(now), tilecache.Midnight(now, 1, q.loc), now)
}
