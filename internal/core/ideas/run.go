package ideas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// firstLook is how far back a test looks first. A year takes four times as long to read, so only an idea that still needs
// more people gets that.
const firstLook = 90 * day

// trial is an idea in a test.
type trial struct {
	stored
	found *found  // by the last look that worked, nil when none did
	who   counted // who came, in that look
	err   error   // what kept the idea from being tested
}

// asks is what a test asks about an idea, which is the ith of those that are read together.
func (t *trial) asks(i int) asked {
	return asked{
		idea: i, tries: t.tries, again: t.HasTest(), comesBack: t.GetOutcome().HasSecondWeekReturn(), written: t.GetCreateTime().AsTime(),
	}
}

// Test tests one of the project's ideas now, and returns it as it is then. Whoever asks for the same one meanwhile waits
// for that test. It returns ErrNotFound when the project has no such idea, and the error of a read that failed, such as an
// *insights.LimitError. The idea then keeps the test it had.
func (s *Service) Test(ctx context.Context, projectID, id string, now time.Time) (*ideasv1.Idea, error) {
	find := func() (stored, error) {
		saved, err := s.saved(ctx, projectID)
		if err != nil {
			return stored{}, err
		}
		i := slices.IndexFunc(saved, func(idea stored) bool { return idea.GetId() == id })
		if i < 0 {
			return stored{}, ErrNotFound
		}
		return saved[i], nil
	}
	err := s.testing.once(ctx, projectID+"/"+id, func() error {
		idea, err := find()
		if err != nil {
			return err
		}
		t := &trial{stored: idea}
		s.testAlike(ctx, projectID, []*trial{t}, now)
		return t.err
	})
	if err != nil {
		return nil, err
	}
	idea, err := find()
	if err != nil {
		return nil, err
	}
	return idea.Idea, s.linkGoals(ctx, projectID, idea.Idea)
}

// testAlike tests ideas about one outcome, which share what is read, and stores what it finds. Those with an err keep the
// test they had, and any but ErrNotFound has been logged.
func (s *Service) testAlike(ctx context.Context, projectID string, trials []*trial, now time.Time) {
	reading := insights.StopInTime(ctx) // so what was found can still be stored
	midnight := now.UTC().Truncate(day)
	w := window{midnight.Add(-firstLook), midnight}
	year := midnight.Add(-longest)
	var counting time.Time
	if trials[0].GetOutcome().HasSecondWeekReturn() {
		var err error
		if counting, err = s.countingFrom(reading, projectID, now); err != nil {
			for _, t := range trials {
				t.err = err
			}
			return
		}
		w.until = midnight.Add(-secondWeekOver)
		w.from, year = latest(w.from, counting), latest(year, counting)
		if counting.IsZero() {
			year = w.from // whom pug can't recognize later it can't in a year either
		}
	}
	s.lookAt(reading, projectID, trials, w)
	if year.Before(w.from) {
		var unclear []*trial
		for _, t := range trials {
			if t.found != nil && t.found.everybody.verdict == ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
				unclear = append(unclear, t)
			}
		}
		s.lookAt(reading, projectID, unclear, window{year, w.until})
	}
	for _, t := range trials {
		if t.found != nil { // also when the year couldn't be read: what the 90 days say is better than nothing
			t.err = s.keep(ctx, projectID, t, counting, now)
		}
	}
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
				t.found, t.who = &f, who
			}
		})
		if err != nil {
			for _, t := range together {
				t.err = err
			}
		}
	}
}

// keep stores the test of an idea that ran at a time. When a newer one was stored meanwhile, that one stays.
func (s *Service) keep(ctx context.Context, projectID string, t *trial, counting, at time.Time) error {
	err := pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		writes := s.writes.WithTx(tx)
		row, err := writes.LockIdeaTest(ctx, dbwrite.LockIdeaTestParams{ProjectID: projectID, ID: t.GetId()})
		if err != nil || row.TestTime.Time.After(at) {
			return err
		}
		before := &ideasv1.IdeaTest{}
		if row.Test != nil {
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Test, before); err != nil {
				return err
			}
		}
		test := settle(before, *t.found, at)
		test.SetArrivalCount(int64(t.who.came.n()))
		test.SetReachedCount(int64(t.who.came.reached))
		test.SetCookielessCount(t.who.cookieless)
		if !t.who.first.IsZero() {
			test.SetFirstArrivalTime(timestamppb.New(t.who.first))
		}
		if !counting.IsZero() {
			test.SetCountingStartTime(timestamppb.New(counting))
		}
		data, err := protojson.Marshal(test)
		if err != nil {
			return err
		}
		return writes.SaveIdeaTest(ctx, dbwrite.SaveIdeaTestParams{
			ProjectID: projectID, ID: t.GetId(), Test: data, TestTime: pgtype.Timestamptz{Time: at, Valid: true},
		})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows): // deleted meanwhile
		return ErrNotFound
	case err != nil:
		return broken(ctx, fmt.Errorf("store the test of idea %s: %w", t.GetId(), err))
	}
	return nil
}

// runs has something run once at a time for each key.
type runs struct{ running sync.Map } // *run by key

// run is one that others may wait for. Its error is set once done is closed.
type run struct {
	done     chan struct{}
	answered bool // false when its request ended first, or it panicked
	err      error
}

// once runs do, or waits for the run with this key that somebody else started, and returns its error. When that one ended
// only because its request did, it runs do after all.
func (r *runs) once(ctx context.Context, key string, do func() error) error {
	own := &run{done: make(chan struct{})}
	for {
		v, running := r.running.LoadOrStore(key, own)
		if !running {
			// Deferred, since a panic is recovered from further up.
			defer close(own.done)
			defer r.running.Delete(key)
			own.err = do()
			own.answered = own.err == nil || ctx.Err() == nil
			return own.err
		}
		other := v.(*run)
		select {
		case <-other.done:
		case <-ctx.Done():
			return broken(ctx, fmt.Errorf("wait for a running test: %w", ctx.Err()))
		}
		if other.answered {
			return other.err
		}
	}
}
