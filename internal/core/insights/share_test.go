package insights

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// slowConn answers each query with one row, after as long as takes says. It notes how long after
// start each query began.
type slowConn struct {
	driver.Conn
	takes func(sql string) time.Duration
	start time.Time
	mu    sync.Mutex
	began map[string]time.Duration
}

func newSlowConn(takes func(sql string) time.Duration) *slowConn {
	return &slowConn{takes: takes, start: time.Now(), began: map[string]time.Duration{}}
}

func (c *slowConn) Query(ctx context.Context, sql string, _ ...any) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.began[sql] = time.Since(c.start)
	return &slowRows{ctx: ctx, takes: c.takes(sql)}, nil
}

type slowRows struct {
	heldRows
	ctx   context.Context
	takes time.Duration
	err   error
}

func (r *slowRows) Next() bool {
	if r.read {
		return false
	}
	select {
	case <-time.After(r.takes):
		return r.heldRows.Next()
	case <-r.ctx.Done():
		r.err = r.ctx.Err()
		return false
	}
}

func (r *slowRows) Err() error { return r.err }

func tenSeconds(string) time.Duration { return 10 * time.Second }

// A project's queries past its share wait, in the order they came. Another project's don't.
func TestAProjectsQueriesTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newSlowConn(tenSeconds)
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

// A query may wait 45 seconds for its turn and then run for 45, but no longer than its request can
// wait for the answer. Whoever asked hears which it was. The copies of an executor share its turns.
func TestHowLongAQueryMayTake(t *testing.T) {
	const never = 24 * time.Hour
	for name, tc := range map[string]struct {
		request time.Duration // how long the request may take; 0 is as long as it likes
		waits   time.Duration // until its turn is free
		want    error
		after   time.Duration
	}{
		"no turn":                          {0, never, errTooManyQueries, 45 * time.Second},
		"no turn, for the app":             {time.Minute, never, errTooManyQueries, 45 * time.Second},
		"no turn, 30 seconds to answer":    {30 * time.Second, never, errTooManyQueries, 27 * time.Second},
		"a turn at once":                   {0, 0, errTooSlow, 45 * time.Second},
		"a turn at once, for the app":      {time.Minute, 0, errTooSlow, 45 * time.Second},
		"a turn at once, 30 seconds":       {30 * time.Second, 0, errOutOfTime, 27 * time.Second},
		"a turn at once, 2 seconds":        {2 * time.Second, 0, errOutOfTime, 1800 * time.Millisecond},
		"a turn after 40 seconds":          {0, 40 * time.Second, errTooSlow, 85 * time.Second},
		"a turn after 10, for the app":     {time.Minute, 10 * time.Second, errTooSlow, 55 * time.Second},
		"a turn after 40, for the app":     {time.Minute, 40 * time.Second, errOutOfTime, 57 * time.Second},
		"a turn after 40, 2 minutes (MCP)": {2 * time.Minute, 40 * time.Second, errTooSlow, 85 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				executor := NewExecutor(endlessConn{}, WithProjectShare(1))
				others, leave := context.WithCancel(t.Context())
				var busy sync.WaitGroup
				if tc.waits > 0 {
					busy.Go(func() { _, _ = executor.forCron(1).QueryStringColumn(others, "p", "SELECT 1", nil) }) // it has no time limit
					synctest.Wait()
					time.AfterFunc(tc.waits, leave)
				}
				ctx := t.Context()
				if tc.request > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.request)
					defer cancel()
				}

				logs := captureLogs(t)
				began := time.Now()
				_, err := executor.QueryStringColumn(ctx, "p", "SELECT 2", nil)
				if took := time.Since(began); !errors.Is(err, tc.want) || took != tc.after {
					t.Errorf("after %s: %v, want %v after %s", took, err, tc.want, tc.after)
				}
				says, waited := "hit a limit", tc.waits
				switch {
				case errors.Is(tc.want, errTooManyQueries):
					says, waited = "got no turn", tc.after
				case errors.Is(tc.want, errOutOfTime):
					says = "ran out of time"
				}
				var mine []string // the query that held the turn logs too, once it's canceled
				for line := range strings.Lines(logs.String()) {
					if strings.Contains(line, "SELECT 2") {
						mine = append(mine, line)
					}
				}
				if len(mine) != 1 || !strings.Contains(mine[0], "level=WARN") || !strings.Contains(mine[0], says) ||
					!strings.Contains(mine[0], "project_id=p") || !strings.Contains(mine[0], "waited="+waited.String()) {
					t.Errorf("logged %q, want one warning that it %s after a wait of %s, with its project", mine, says, waited)
				}
				leave()
				busy.Wait()
			})
		})
	}
}

// Whoever gives up leaves the line, and those behind move up.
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
		"its time was up": {want: errTooManyQueries, giveUp: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 4*time.Second)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := newSlowConn(tenSeconds)
				executor := NewExecutor(conn, WithProjectShare(1))
				var asked sync.WaitGroup
				ask := func(ctx context.Context, sql string, want error) {
					asked.Go(func() {
						if _, err := executor.QueryStringColumn(ctx, "p", sql, nil); !errors.Is(err, want) {
							t.Errorf("%s after %s: %v, want %v", sql, time.Since(conn.start), err, want)
						}
					})
					synctest.Wait()
				}
				ctx, cancel := tc.giveUp(t.Context())
				defer cancel()
				ask(t.Context(), "first", nil)
				ask(t.Context(), "second", nil)
				ask(ctx, "gives up", tc.want)
				ask(t.Context(), "last", nil)
				asked.Wait()
				if want := map[string]time.Duration{"first": 0, "second": 10 * time.Second, "last": 20 * time.Second}; !maps.Equal(conn.began, want) {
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
		conn   driver.Conn
		scan   func(driver.Rows) error
		panics any
	}{
		"answered":        {conn: rowConn{}, scan: fine},
		"refused":         {conn: streamConn{err: io.ErrUnexpectedEOF}, scan: fine},
		"failed midway":   {conn: streamConn{err: io.ErrUnexpectedEOF, midStream: true}, scan: fine},
		"ran out of time": {conn: endlessConn{}, scan: fine},
		"failed to scan":  {conn: rowConn{}, scan: func(driver.Rows) error { return io.ErrUnexpectedEOF }},
		"panicked":        {conn: rowConn{}, scan: func(driver.Rows) error { panic("boom") }, panics: "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				executor := NewExecutor(tc.conn, WithProjectShare(1))
				func() {
					defer func() {
						if got := recover(); got != tc.panics {
							t.Errorf("it panicked with %v, want %v", got, tc.panics)
						}
					}()
					_ = executor.ch.eachRow(t.Context(), "test", "p", "SELECT 1", nil, tc.scan)
				}()
				if !executor.ch.share.projects["p"].TryAcquire(1) {
					t.Error("its turn is still taken")
				}
			})
		})
	}
}

// Half of a server's only connection is none, and its queries still have to run, one at a time.
func TestAProjectHasAtLeastOneTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newSlowConn(tenSeconds)
		executor := NewExecutor(conn, WithProjectShare(0))
		var asked sync.WaitGroup
		for _, sql := range []string{"first", "second"} {
			asked.Go(func() {
				if _, err := executor.QueryStringColumn(t.Context(), "p", sql, nil); err != nil {
					t.Errorf("%s: %v", sql, err)
				}
			})
			synctest.Wait()
		}
		asked.Wait()
		if want := map[string]time.Duration{"first": 0, "second": 10 * time.Second}; !maps.Equal(conn.began, want) {
			t.Errorf("they began after %v, want %v", conn.began, want)
		}
	})
}

// A query that waited in another project's line would let that project hold this one up.
func TestEveryQueryWaitsInItsProjectsLine(t *testing.T) {
	check := func(name string, ask func(*Executor) error, want ...string) {
		executor := NewExecutor(rowConn{}, WithProjectShare(1))
		if err := ask(executor); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := slices.Sorted(maps.Keys(executor.ch.share.projects)); !slices.Equal(got, want) {
			t.Errorf("%s took turns of %q, want %q", name, got, want)
		}
	}
	for typ, spec := range everyInsight() {
		check(typ.String(), func(e *Executor) error {
			_, err := ExecuteQuery(t.Context(), e, "p", askAt(storedNow, spec), storedNow)
			return err
		}, "p")
	}
	for name := range executorQueries(NewExecutor(rowConn{})) {
		ask := func(e *Executor) error { return executorQueries(e)[name](t.Context()) }
		if name == "QueryTopKProfiles" {
			check(name, ask) // see TestARankingsNamesNeedNoTurn
			continue
		}
		check(name, ask, "p")
	}
}

// A ranking of users that is ready doesn't go back in line for their names, and goes out without
// them when they take too long.
func TestARankingsNamesNeedNoTurn(t *testing.T) {
	const ranking = 20 * time.Second
	for name, tc := range map[string]struct {
		names time.Duration
		after time.Duration
		named bool
	}{
		"quick names": {names: time.Second, after: 21 * time.Second, named: true},
		"slow names":  {names: time.Hour, after: 57 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := newSlowConn(func(sql string) time.Duration {
					if strings.Contains(sql, "toJSONString(argMax(properties") {
						return tc.names
					}
					return ranking
				})
				executor := NewExecutor(conn, WithProjectShare(1))
				executor.partial = new(atomic.Bool)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var asked sync.WaitGroup
				asked.Go(func() {
					resp, err := ExecuteQuery(ctx, executor, "p", topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER), storedNow)
					rows := resp.GetTopK().GetRows()
					if took := time.Since(conn.start); err != nil || len(rows) != 1 || rows[0].HasProfile() != tc.named || took != tc.after {
						t.Errorf("after %s: %v, %v; want one user, named %t, after %s", took, rows, err, tc.named, tc.after)
					}
					if executor.partial.Load() == tc.named {
						t.Errorf("partial = %t, want %t", executor.partial.Load(), !tc.named)
					}
				})
				synctest.Wait()
				for range 3 {
					asked.Go(func() { _, _ = executor.QueryStringColumn(ctx, "p", "SELECT 1", nil) })
				}
				asked.Wait()
			})
		})
	}
}

// What a run costs says whether its answer is stored and its tile kept warm. A wait for a turn
// costs nothing, but a query that ran meanwhile does.
func TestWhatARunCosts(t *testing.T) {
	svc := NewService(NewExecutor(rowConn{}), insightstest.NoRedis())
	svc.pace = fastRuns // no run takes a lock
	funnel := askAt(storedNow, everyInsight()[insightsv1.InsightType_INSIGHT_TYPE_FUNNEL])
	for name, tc := range map[string]struct {
		req   *insightsv1.QueryRequest
		takes []time.Duration // how long its queries run, in the order they start
		want  time.Duration
	}{
		"one query":                       {total(storedNow, 0), []time.Duration{2 * time.Second}, 2 * time.Second},
		"two at once, the slow one first": {funnel, []time.Duration{10 * time.Second, time.Second}, 10 * time.Second},
		"two at once, the fast one first": {funnel, []time.Duration{time.Second, 10 * time.Second}, 10 * time.Second},
		"a ranking, then its names":       {topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER), []time.Duration{3 * time.Second, 2 * time.Second}, 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left := tc.takes
				executor := NewExecutor(newSlowConn(func(string) time.Duration {
					took := left[0]
					left = left[1:]
					return took
				}), WithProjectShare(1))
				_, giveBack, err := executor.ch.share.turn(t.Context(), "p")
				if err != nil {
					t.Fatal(err)
				}
				time.AfterFunc(5*time.Second, giveBack)

				a := &asked{svc: svc, executor: executor, projectID: "p", req: tc.req, now: storedNow, since: time.Now()}
				if r := a.timed(t.Context(), tilecache.Run{}); r.err != nil || len(left) != 0 || r.took != tc.want {
					t.Errorf("it cost %s, %v with %d queries left; want %s", r.took, r.err, len(left), tc.want)
				}
			})
		})
	}
}

// A slow chart's trace shows how much of its time was the wait. A query that didn't wait adds nothing.
func TestAWaitShowsInTheTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	before := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	defer otel.SetTracerProvider(before)
	synctest.Test(t, func(t *testing.T) {
		executor := NewExecutor(newSlowConn(tenSeconds), WithProjectShare(1))
		var asked sync.WaitGroup
		for range 2 {
			asked.Go(func() { _, _ = executor.QueryStringColumn(t.Context(), "p", "SELECT 1", nil) })
			time.Sleep(time.Second)
		}
		asked.Wait()
	})
	spans := recorder.Ended()
	if len(spans) != 1 || spans[0].Name() != "insights.wait_for_turn" || spans[0].EndTime().Sub(spans[0].StartTime()) != 9*time.Second {
		t.Errorf("spans = %v, want one insights.wait_for_turn of 9s", spans)
	}
}
