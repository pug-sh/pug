package insights

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"golang.org/x/sync/semaphore"

	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
)

// maxWait is how long a query waits for its turn, unless its request's time is up before.
const maxWait = 45 * time.Second

var errTooManyQueries = &LimitError{commonerrorsv1.ErrorReason_ERROR_REASON_TOO_MANY_QUERIES,
	"This project has too many queries running. Try again in a moment."}

// share lets each project run only so many queries at once, so that no single one can take all of
// this server's ClickHouse connections. A query past it waits for its turn, first come, first served.
type share struct {
	queries int64         // how many of a project's run at once
	wait    time.Duration // how long one waits

	mu       sync.Mutex
	projects map[string]*semaphore.Weighted // each that has asked since the server started
}

// WithProjectShare lets each project run at most that many queries at once, and at least one.
func WithProjectShare(queries int) ExecutorOption {
	return func(e *Executor) { e.ch.share = newShare(queries) }
}

func newShare(queries int) *share {
	return &share{queries: int64(max(1, queries)), wait: maxWait, projects: map[string]*semaphore.Weighted{}}
}

// turn waits until one more of the project's queries may run, and returns how long that took. The
// caller calls end once the query has run. A nil share makes nobody wait.
func (s *share) turn(ctx context.Context, projectID string) (waited time.Duration, end func(), err error) {
	if s == nil {
		return 0, func() {}, nil
	}
	s.mu.Lock()
	running, ok := s.projects[projectID]
	if !ok {
		running = semaphore.NewWeighted(s.queries)
		s.projects[projectID] = running
	}
	s.mu.Unlock()

	end = func() { running.Release(1) }
	if running.TryAcquire(1) { // it fails while others wait
		return 0, end, nil
	}
	ctx, span := otel.Tracer("insights").Start(ctx, "insights.wait_for_turn")
	defer span.End()
	ctx, cancel := until(ctx, s.wait)
	defer cancel()
	began := time.Now()
	err = running.Acquire(ctx, 1)
	waited = time.Since(began)
	if err == nil {
		return waited, end, nil
	}
	if cause := context.Cause(ctx); errors.Is(cause, errTimeUp) || errors.Is(cause, errRequestTimeUp) {
		err = errTooManyQueries
	}
	return waited, nil, err
}

// heldTurn is a turn that more than one query runs in.
type heldTurn struct{ end func() } // nil until the first of them has it

// inOneTurn returns a copy of e whose queries, one after the other, run in a single turn, which the
// caller ends.
func (e *Executor) inOneTurn() (_ *Executor, end func()) {
	held := &heldTurn{}
	one := *e
	one.ch.held = held
	return &one, func() {
		if held.end != nil {
			held.end()
		}
	}
}

// turn waits for the project's next turn, unless c holds one already.
func (c limitedConn) turn(ctx context.Context, projectID string) (waited time.Duration, end func(), err error) {
	if c.held == nil {
		return c.share.turn(ctx, projectID)
	}
	if c.held.end == nil {
		waited, c.held.end, err = c.share.turn(ctx, projectID)
	}
	return waited, func() {}, err
}

// asOneQuery returns a copy of e for one query of a run. What the caller computes over its answer,
// until it calls end, counts as the query still running.
func (e *Executor) asOneQuery() (_ *Executor, end func()) {
	one, own, began := *e, new(spent), time.Now()
	one.ch.spent = own
	return &one, func() { e.ch.spent.add(own.waited, own.cost(time.Since(began))) }
}

// spent is the longest that any query of a run waited for its turn, and the longest that any ran.
type spent struct {
	mu          sync.Mutex
	waited, ran time.Duration
}

func (s *spent) add(waited, ran time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waited, s.ran = max(s.waited, waited), max(s.ran, ran)
}

// cost is how long a run that took so long takes when no query waits. It is never less than the
// longest query, since one can run while another waits.
func (s *spent) cost(took time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(took-s.waited, s.ran)
}
