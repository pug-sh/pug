package insights

import (
	"context"
	"errors"
	"io"
	"log/slog"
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

// slowConn answers each query as answer says: with one row or an error, after some time. It notes
// how long after start each query began, and the most that were open at once.
type slowConn struct {
	driver.Conn
	answer     func(sql string) (time.Duration, error)
	empty      bool // its answers have no row
	start      time.Time
	mu         sync.Mutex
	began      map[string]time.Duration
	open, most int
}

func newSlowConn(answer func(sql string) (time.Duration, error)) *slowConn {
	return &slowConn{answer: answer, start: time.Now(), began: map[string]time.Duration{}}
}

func (c *slowConn) Query(ctx context.Context, sql string, _ ...any) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.began[sql] = time.Since(c.start)
	c.open++
	c.most = max(c.most, c.open)
	takes, err := c.answer(sql)
	return &slowRows{conn: c, ctx: ctx, takes: takes, fails: err}, nil
}

type slowRows struct {
	heldRows
	conn  *slowConn
	ctx   context.Context
	takes time.Duration
	fails error // how it ends, if not with its row
	err   error
}

func (r *slowRows) Next() bool {
	if r.read {
		return false
	}
	select {
	case <-time.After(r.takes):
		r.err = r.fails
		return r.err == nil && !r.conn.empty && r.heldRows.Next()
	case <-r.ctx.Done():
		r.err = r.ctx.Err()
		return false
	}
}

func (r *slowRows) Err() error { return r.err }

func (r *slowRows) Close() error {
	r.conn.mu.Lock()
	defer r.conn.mu.Unlock()
	r.conn.open--
	return nil
}

func tenSeconds(string) (time.Duration, error) { return 10 * time.Second, nil }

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
				executor.ch.patience = never // as if ClickHouse had reported progress
				others, leave := context.WithCancel(t.Context())
				var busy sync.WaitGroup
				if tc.waits > 0 {
					busy.Go(func() { _, _ = executor.ForCron(1, 0).QueryStringColumn(others, "p", "SELECT 1", nil) }) // it has no time limit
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
	check := func(name string, ask func(*Executor) error) {
		executor := NewExecutor(rowConn{}, WithProjectShare(1))
		if err := ask(executor); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		share := executor.ch.share
		if got := slices.Collect(maps.Keys(share.projects)); !slices.Equal(got, []string{"p"}) {
			t.Errorf("%s took turns of %q, want p's", name, got)
			return
		}
		if !share.projects["p"].TryAcquire(1) {
			t.Errorf("%s never gave its turn back", name)
		}
		share.wait = 0
		if err := ask(executor); !errors.Is(err, errTooManyQueries) {
			t.Errorf("%s without a turn: %v, want %v", name, err, errTooManyQueries)
		}
	}
	for name, spec := range everyInsight() {
		check(name, func(e *Executor) error {
			_, err := ExecuteQuery(t.Context(), e, "p", askAt(storedNow, spec), storedNow)
			return err
		})
	}
	for name := range executorQueries(NewExecutor(rowConn{})) {
		check(name, func(e *Executor) error { return executorQueries(e)[name](t.Context()) })
	}
}

// A ranking of users that is ready doesn't go back in line for their names, nor do they run beside
// its project's share. It goes out without them when they fail or take too long.
func TestARankingKeepsItsTurnForItsNames(t *testing.T) {
	for name, tc := range map[string]struct {
		names  time.Duration // how long they take, once the ranking is ready after 20 seconds
		fail   error
		leaves time.Duration // when its viewer leaves
		want   error
		named  bool
		after  time.Duration
	}{
		"quick names":       {names: time.Second, leaves: time.Hour, named: true, after: 21 * time.Second},
		"slow names":        {names: time.Hour, leaves: time.Hour, after: 57 * time.Second},
		"names that fail":   {names: time.Second, fail: io.ErrUnexpectedEOF, leaves: time.Hour, after: 21 * time.Second},
		"its viewer leaves": {names: time.Hour, leaves: 30 * time.Second, want: context.Canceled, after: 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := newSlowConn(func(sql string) (time.Duration, error) {
					if strings.Contains(sql, "toJSONString(argMax(properties") {
						return tc.names, tc.fail
					}
					return 20 * time.Second, nil
				})
				executor := NewExecutor(conn, WithProjectShare(1))
				executor.ch.share.wait = time.Hour // for the next query
				executor.partial = new(atomic.Bool)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				time.AfterFunc(tc.leaves, cancel)
				var asked sync.WaitGroup
				asked.Go(func() {
					resp, err := ExecuteQuery(ctx, executor, "p", topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER), storedNow)
					if took := time.Since(conn.start); !errors.Is(err, tc.want) || took != tc.after {
						t.Errorf("after %s: %v, want %v after %s", took, err, tc.want, tc.after)
					}
					if err != nil {
						return
					}
					if rows := resp.GetTopK().GetRows(); len(rows) != 1 || rows[0].HasProfile() != tc.named || executor.partial.Load() == tc.named {
						t.Errorf("it answered %v, partial %t; want one user, named %t", rows, executor.partial.Load(), tc.named)
					}
				})
				synctest.Wait()
				asked.Go(func() { _, _ = executor.QueryStringColumn(t.Context(), "p", "next", nil) })
				asked.Wait()
				if conn.most != 1 || conn.began["next"] != tc.after {
					t.Errorf("the next query began after %s, with up to %d at once; want %s and 1", conn.began["next"], conn.most, tc.after)
				}
			})
		})
	}
}

// Nor does a split funnel go back in line for its step times, which wait for its counts.
func TestASplitFunnelKeepsItsTurnForItsTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newSlowConn(tenSeconds)
		executor := NewExecutor(conn, WithProjectShare(1))
		var asked sync.WaitGroup
		asked.Go(func() {
			if _, err := ExecuteQuery(t.Context(), executor, "p", askAt(storedNow, everyInsight()["a split funnel"]), storedNow); err != nil {
				t.Error(err)
			}
		})
		synctest.Wait()
		asked.Go(func() { _, _ = executor.QueryStringColumn(t.Context(), "p", "next", nil) })
		asked.Wait()
		if began := conn.began["next"]; began != 20*time.Second || conn.most != 1 {
			t.Errorf("the next query began after %s, with up to %d at once; want 20s and 1", began, conn.most)
		}
	})
}

// slowComputing makes the computing of a funnel without users take that long, at the line it logs.
type slowComputing struct {
	slog.Handler
	takes time.Duration
}

func (slowComputing) Enabled(context.Context, slog.Level) bool { return true }

func (h slowComputing) Handle(_ context.Context, line slog.Record) error {
	if strings.HasPrefix(line.Message, "funnel timing: no matching users") {
		time.Sleep(h.takes)
	}
	return nil
}

// What a run costs says whether its answer is stored and its tile kept warm. A wait for a turn
// costs nothing, but what ran or was computed meanwhile does.
func TestWhatARunCosts(t *testing.T) {
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	svc := NewService(NewExecutor(rowConn{}), insightstest.NoRedis())
	svc.pace = fastRuns // no run takes a lock
	funnel := askAt(storedNow, everyInsight()[insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.String()])
	split := askAt(storedNow, everyInsight()["a split funnel"])
	for name, tc := range map[string]struct {
		req      *insightsv1.QueryRequest
		takes    []time.Duration // how long its queries run, in the order they start
		computes time.Duration   // how long a funnel computes over one of its answers
		want     time.Duration
	}{
		"one query":                       {total(storedNow, 0), []time.Duration{2 * time.Second}, 0, 2 * time.Second},
		"two at once, the slow one first": {funnel, []time.Duration{10 * time.Second, time.Second}, 0, 10 * time.Second},
		"two at once, the fast one first": {funnel, []time.Duration{time.Second, 10 * time.Second}, 0, 10 * time.Second},
		"two at once, and computing":      {funnel, []time.Duration{3 * time.Second, 3 * time.Second}, 2 * time.Second, 5 * time.Second},
		"counts, then their times":        {split, []time.Duration{3 * time.Second, 2 * time.Second}, 0, 5 * time.Second},
		"a ranking, then its names":       {topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER), []time.Duration{3 * time.Second, 2 * time.Second}, 0, 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			slog.SetDefault(slog.New(slowComputing{slog.DiscardHandler, tc.computes}))
			for range 50 { // either query of a funnel can be the first
				synctest.Test(t, func(t *testing.T) {
					left := tc.takes
					conn := newSlowConn(func(string) (time.Duration, error) {
						took := left[0]
						left = left[1:]
						return took, nil
					})
					conn.empty = tc.computes > 0
					executor := NewExecutor(conn, WithProjectShare(1))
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
			}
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
