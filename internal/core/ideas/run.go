package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// firstLook is how far back a test looks first. A year takes four times as long to read, so only an idea that still needs
// more people gets that.
const firstLook = 90 * day

// trial is an idea in a test.
type trial struct {
	stored
	byPug bool    // it is part of a search
	found *found  // by the last look that worked, nil when none did
	who   counted // who came, in that look
	did   side    // who of them did it
	err   error   // what kept the idea from being tested
}

// asks is what a test asks about an idea, which is the ith of those that are read together.
func (t *trial) asks(i int) asked {
	return asked{
		idea: i, tries: t.tries, again: t.byPug || t.HasTest(),
		comesBack: t.GetOutcome().HasSecondWeekReturn(), written: t.GetCreateTime().AsTime(),
	}
}

// result is the idea's test after a look at people that ran at a time. New people count from counting on.
func (t *trial) result(counting, at time.Time) *ideasv1.IdeaTest {
	test := settle(t.GetTest(), *t.found, at)
	test.SetArrivalCount(int64(t.who.came.n()))
	test.SetReachedCount(int64(t.who.came.reached))
	test.SetDidCount(int64(t.did.n()))
	test.SetCookielessCount(t.who.cookieless)
	if !t.who.first.IsZero() {
		test.SetFirstArrivalTime(timestamppb.New(t.who.first))
	}
	if !counting.IsZero() {
		test.SetCountingStartTime(timestamppb.New(counting))
	}
	return test
}

// Test tests one of the project's ideas now, by the days of the project's timezone, and returns it as it is then. Whoever asks
// for the same one meanwhile waits for that test. It returns ErrNotFound when the project has no such idea, and the error of a
// read that failed, such as an *insights.LimitError. The idea then keeps the test it had.
func (s *Service) Test(ctx context.Context, projectID, timezone, id string, now time.Time) (*ideasv1.Idea, error) {
	return s.testing.once(ctx, projectID+"/"+id, func() (*ideasv1.Idea, error) {
		known, err := s.known(ctx, projectID, id) // first, so that nothing can fail once the test is stored
		if err != nil {
			return nil, err
		}
		idea, err := s.one(ctx, projectID, id)
		if err != nil {
			return nil, err
		}
		t := &trial{stored: idea}
		s.testAlike(ctx, projectID, []*trial{t}, byClock(ctx, projectID, timezone, now))
		if t.err != nil {
			return nil, t.err
		}
		known.link(t.Idea)
		return t.Idea, nil
	})
}

// byClock is now by a project's clock. In a time zone that this server doesn't know it is in UTC, with a warning.
func byClock(ctx context.Context, projectID, timezone string, now time.Time) time.Time {
	loc, err := tzx.Load(timezone)
	if err != nil {
		slog.WarnContext(ctx, "a project's reporting zone doesn't load here, so its ideas are tested by days in UTC",
			slog.String("project_id", projectID), slogx.Error(err))
		loc = time.UTC
	}
	return now.In(loc)
}

// midnight is when the day of t began by the clock t is by, or the one that was so long before it, in whole days.
func midnight(t time.Time, before time.Duration) time.Time {
	y, m, d := t.Date()
	return tzx.DayStart(t.Location(), y, m, d-int(before/day))
}

// testAlike tests ideas about one outcome, which share what is read, and stores what it finds. now is by the project's clock.
// The trials then have the ideas as they are stored. Those with an err keep the test they had, and any but ErrNotFound has
// been logged.
func (s *Service) testAlike(ctx context.Context, projectID string, trials []*trial, now time.Time) {
	reading := insights.StopInTime(ctx) // so what was found can still be stored
	p, err := s.periods(reading, projectID, trials[0].GetOutcome(), now)
	if err != nil {
		for _, t := range trials {
			t.err = err
		}
		return
	}
	s.lookTwice(reading, projectID, trials, p)
	for _, t := range trials {
		if t.found != nil { // also when the year couldn't be read: what the 90 days say is better than nothing
			t.err = s.keep(ctx, projectID, t, p.counting, now)
		}
	}
}

// periods are when those came whom a test looks at.
type periods struct {
	recent, year window
	counting     time.Time // from when on new people count. Zero for an outcome that is an event, and while nobody can be recognized later
}

// periods returns those of an outcome, until the last midnight of the project's clock that now is by. For coming back both end
// two weeks earlier, and neither begins before new people count.
func (s *Service) periods(ctx context.Context, projectID string, outcome *ideasv1.Outcome, now time.Time) (periods, error) {
	today := midnight(now, 0)
	p := periods{recent: window{midnight(now, firstLook), today}, year: window{midnight(now, longest), today}}
	if !outcome.HasSecondWeekReturn() {
		return p, nil
	}
	var err error
	if p.counting, err = s.countingFrom(ctx, projectID, now); err != nil {
		return periods{}, err
	}
	for _, w := range []*window{&p.recent, &p.year} {
		w.from, w.until = latest(w.from, p.counting), w.until.Add(-secondWeekOver)
	}
	if p.counting.IsZero() {
		p.year = p.recent // whom pug can't recognize later it can't in a year either
	}
	return p, nil
}

// lookTwice looks at who came lately, and for the ideas that still need more people at who came in a year.
func (s *Service) lookTwice(ctx context.Context, projectID string, trials []*trial, p periods) {
	s.lookAt(ctx, projectID, trials, p.recent)
	if !p.year.from.Before(p.recent.from) {
		return
	}
	var unclear []*trial
	for _, t := range trials {
		if t.found != nil && t.found.everybody.verdict == ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
			unclear = append(unclear, t)
		}
	}
	s.lookAt(ctx, projectID, unclear, p.year)
}

func latest(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

// lookAt looks at who came in a window, for each idea.
func (s *Service) lookAt(ctx context.Context, projectID string, trials []*trial, w window) {
	ideas := make([]stored, len(trials))
	for i, t := range trials {
		ideas[i] = t.stored
	}
	for _, batch := range batches(projectID, ideas) {
		together := trials[:len(batch)]
		trials = trials[len(batch):]
		err := s.read(ctx, projectID, batch, w, func(c crowd, who counted) {
			for i, t := range together {
				f := look(c, t.asks(i), w.until)
				t.found, t.who, t.did = &f, who, who.did[i]
			}
		})
		if err != nil {
			for _, t := range together {
				t.err = err
			}
		}
	}
}

// keep stores the test of an idea that ran at a time. When somebody else tested it meanwhile, theirs stays: this one was
// worked out without it, and every test after the first has a wider range. A test of a later time stays too, which a request
// finds that waited before it read the idea.
func (s *Service) keep(ctx context.Context, projectID string, t *trial, counting, at time.Time) error {
	data, err := protojson.Marshal(t.result(counting, at))
	if err != nil {
		return broken(ctx, fmt.Errorf("encode the test of idea %s: %w", t.GetId(), err))
	}
	row, err := s.writes.SaveIdeaTest(ctx, dbwrite.SaveIdeaTestParams{
		ProjectID: projectID, ID: t.GetId(), Test: data, TestTime: pgtype.Timestamptz{Time: at, Valid: true}, LastTestTime: t.tested,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		t.stored, err = s.one(ctx, projectID, t.GetId())
		return err
	case err != nil:
		return broken(ctx, fmt.Errorf("store the test of idea %s: %w", t.GetId(), err))
	}
	if t.stored, err = decode(dbread.Idea(row)); err != nil {
		return broken(ctx, err)
	}
	return nil
}

// runs has something run once at a time for each key.
type runs[T any] struct{ running sync.Map } // *run[T] by key

// run is one that others may wait for. What it found is set once done is closed.
type run[T any] struct {
	done     chan struct{}
	answered bool // false when its request ended first, or it panicked
	found    T
	err      error
}

// once runs do, or waits for the run with this key that somebody else started, and returns what it found. When that one
// ended only because its request did, it runs do after all.
func (r *runs[T]) once(ctx context.Context, key string, do func() (T, error)) (T, error) {
	own := &run[T]{done: make(chan struct{})}
	for {
		v, running := r.running.LoadOrStore(key, own)
		if !running {
			// Deferred, since a panic is recovered from further up.
			defer close(own.done)
			defer r.running.Delete(key)
			own.found, own.err = do()
			own.answered = own.err == nil || ctx.Err() == nil
			return own.found, own.err
		}
		other := v.(*run[T])
		select {
		case <-other.done:
		case <-ctx.Done():
			return own.found, broken(ctx, fmt.Errorf("wait for a running test: %w", ctx.Err()))
		}
		if other.answered {
			return other.found, other.err
		}
	}
}
