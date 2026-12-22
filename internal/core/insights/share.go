package insights

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// maxWait is how long a query waits for its turn. Like queryTimeout, it is up before the app gives
// up on the request.
const maxWait = 45 * time.Second

var errTooManyQueries = &LimitError{"This project has too many queries running. Try again in a moment."}

// share lets each project run only so many queries at once, so that a busy one leaves the rest of
// this server's ClickHouse connections to the others. A query past it waits for its turn, first
// come, first served.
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

// turn waits until one more of the project's queries may run. The caller calls end once it has.
// A nil share makes nobody wait.
func (s *share) turn(ctx context.Context, projectID string) (end func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	s.mu.Lock()
	running, ok := s.projects[projectID]
	if !ok {
		running = semaphore.NewWeighted(s.queries)
		s.projects[projectID] = running
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeoutCause(ctx, s.wait, errTimeUp)
	defer cancel()
	if err := running.Acquire(ctx, 1); err != nil {
		if errors.Is(context.Cause(ctx), errTimeUp) {
			return nil, errTooManyQueries
		}
		return nil, err
	}
	return func() { running.Release(1) }, nil
}
