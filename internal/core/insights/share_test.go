package insights

import (
	"context"
	"errors"
	"io"
	"maps"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// slowConn answers every query at once, and the answer takes 10 seconds to arrive. It notes how
// long after start each query began.
type slowConn struct {
	driver.Conn
	start time.Time
	mu    sync.Mutex
	began map[string]time.Duration
}

func newSlowConn() *slowConn {
	return &slowConn{start: time.Now(), began: map[string]time.Duration{}}
}

func (c *slowConn) Query(_ context.Context, sql string, _ ...any) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.began[sql] = time.Since(c.start)
	return slowRows{}, nil
}

type slowRows struct{ driver.Rows }

func (slowRows) Next() bool   { time.Sleep(10 * time.Second); return false }
func (slowRows) Err() error   { return nil }
func (slowRows) Close() error { return nil }

// A project's queries past its share wait, in the order they came. Another project's don't.
func TestAProjectsQueriesTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newSlowConn()
		executor := NewExecutor(conn, WithProjectShare(2))
		var asked sync.WaitGroup
		for _, q := range []struct{ project, sql string }{{"a", "a1"}, {"a", "a2"}, {"a", "a3"}, {"a", "a4"}, {"a", "a5"}, {"b", "b1"}} {
			asked.Go(func() {
				if _, err := executor.QueryStringColumn(t.Context(), q.project, q.sql, nil); err != nil {
					t.Errorf("%s: %v", q.sql, err)
				}
			})
			time.Sleep(time.Second)
		}
		asked.Wait()
		want := map[string]time.Duration{
			"a1": 0, "a2": time.Second, "a3": 10 * time.Second, "a4": 11 * time.Second, "a5": 20 * time.Second,
			"b1": 5 * time.Second,
		}
		if !maps.Equal(conn.began, want) {
			t.Errorf("they began after %v, want %v", conn.began, want)
		}
	})
}

// A query that gets no turn in 45 seconds is never sent. The copies of an executor share its turns.
func TestAQueryWaitsOnlySoLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		executor := NewExecutor(endlessConn{}, WithProjectShare(1))
		ctx, cancel := context.WithCancel(t.Context())
		var busy sync.WaitGroup
		busy.Go(func() { _, _ = executor.forCron(1).QueryStringColumn(ctx, "p", "SELECT 1", nil) }) // it has no time limit
		synctest.Wait()

		logs := captureLogs(t)
		began := time.Now()
		_, err := executor.QueryStringColumn(t.Context(), "p", "SELECT 1", nil)
		if took := time.Since(began); !errors.Is(err, errTooManyQueries) || took != 45*time.Second {
			t.Errorf("after %s: %v, want %v after 45s", took, err, errTooManyQueries)
		}
		if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, "project_id=p") {
			t.Errorf("logged %q, want one warning that names the project", got)
		}
		cancel()
		busy.Wait()
	})
}

func TestAQuerysTimeStartsWithItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		executor := NewExecutor(endlessConn{}, WithProjectShare(1))
		end, err := executor.ch.share.turn(t.Context(), "p")
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(30*time.Second, end)
		began := time.Now()
		_, err = executor.QueryStringColumn(t.Context(), "p", "SELECT 1", nil)
		if took := time.Since(began); !errors.Is(err, errTooSlow) || took != 30*time.Second+queryTimeout {
			t.Errorf("after %s: %v, want %v after a wait of 30s and %s of running", took, err, errTooSlow, queryTimeout)
		}
	})
}

// Whoever gives up leaves the line, and the next one moves up.
func TestAWaitEndsWithItsRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		giveUp func(context.Context) (context.Context, context.CancelFunc)
		want   error
	}{
		"its viewer left": {want: context.Canceled, giveUp: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(4*time.Second, cancel)
			return ctx, cancel
		}},
		"its own time ran out": {want: context.DeadlineExceeded, giveUp: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 4*time.Second)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := newSlowConn()
				executor := NewExecutor(conn, WithProjectShare(1))
				var asked sync.WaitGroup
				ask := func(ctx context.Context, sql string, want error) {
					asked.Go(func() {
						if _, err := executor.QueryStringColumn(ctx, "p", sql, nil); !errors.Is(err, want) || isLimit(err) {
							t.Errorf("%s after %s: %v, want %v", sql, time.Since(conn.start), err, want)
						}
					})
					synctest.Wait()
				}
				ask(t.Context(), "first", nil)
				ctx, cancel := tc.giveUp(t.Context())
				defer cancel()
				ask(ctx, "gives up", tc.want)
				ask(t.Context(), "last", nil)
				asked.Wait()
				if want := map[string]time.Duration{"first": 0, "last": 10 * time.Second}; !maps.Equal(conn.began, want) {
					t.Errorf("they began after %v, want %v", conn.began, want)
				}
			})
		})
	}
}

// rowConn answers every query with one row.
type rowConn struct{ driver.Conn }

func (rowConn) Query(context.Context, string, ...any) (driver.Rows, error) { return &heldRows{}, nil }

// A query gives its turn back however it ends, or its project would soon have none left.
func TestATurnEndsWithItsQuery(t *testing.T) {
	fine := func(driver.Rows) error { return nil }
	for name, tc := range map[string]struct {
		conn driver.Conn
		scan func(driver.Rows) error
	}{
		"answered":        {rowConn{}, fine},
		"refused":         {streamConn{err: io.ErrUnexpectedEOF}, fine},
		"failed midway":   {streamConn{err: io.ErrUnexpectedEOF, midStream: true}, fine},
		"ran out of time": {endlessConn{}, fine},
		"failed to scan":  {rowConn{}, func(driver.Rows) error { return io.ErrUnexpectedEOF }},
		"panicked":        {rowConn{}, func(driver.Rows) error { panic("boom") }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				executor := NewExecutor(tc.conn, WithProjectShare(1))
				func() {
					defer func() { _ = recover() }()
					_ = executor.ch.eachRow(t.Context(), "test", "p", "SELECT 1", nil, tc.scan)
				}()
				if end, err := executor.ch.share.turn(t.Context(), "p"); err != nil {
					t.Errorf("the next query: %v", err)
				} else {
					end()
				}
			})
		})
	}
}

// Half of a server's only connection is none, and its queries still have to run.
func TestAProjectHasAtLeastOneTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		executor := NewExecutor(rowConn{}, WithProjectShare(0))
		if _, err := executor.QueryStringColumn(t.Context(), "p", "SELECT 1", nil); err != nil {
			t.Error(err)
		}
	})
}
