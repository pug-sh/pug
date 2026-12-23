package insights

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

var storedNow = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

const follow = 5 * time.Millisecond

// Under these every run counts as fast, as slow, or as long enough for the cron's list too.
var (
	fastRuns = pace{slow: time.Hour, listed: time.Hour, follow: follow, renew: tilecache.RenewEvery}
	slowRuns = pace{slow: 0, listed: time.Hour, follow: follow, renew: tilecache.RenewEvery}
	longRuns = pace{slow: 0, listed: 0, follow: follow, renew: tilecache.RenewEvery}
)

// heldConn holds each query until it is sent what the query returns.
type heldConn struct {
	driver.Conn
	started chan struct{}
	ends    chan heldResult
}

type heldResult struct {
	text  string // a top K's value
	value float64
	err   error
}

func (c heldConn) Query(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
	c.started <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-c.ends:
		return &heldRows{result: r}, r.err
	}
}

type heldRows struct {
	driver.Rows
	result heldResult
	read   bool
}

func (r *heldRows) Next() bool {
	first := !r.read
	r.read = true
	return first
}

func (r *heldRows) Scan(dest ...any) error {
	for _, d := range dest {
		switch d := d.(type) {
		case *string:
			*d = r.result.text
		case *float64:
			*d = r.result.value
		}
	}
	return nil
}

func (r *heldRows) Columns() []string { return nil }
func (r *heldRows) Err() error        { return nil }
func (r *heldRows) Close() error      { return nil }

// stored is a service over a real Redis and a ClickHouse whose queries the test ends.
type stored struct {
	*Service

	t    *testing.T
	conn heldConn
}

func newStored(t *testing.T, client *redis.Client) *stored {
	t.Helper()
	client.AddHook(joinHook{})
	conn := heldConn{started: make(chan struct{}, 8), ends: make(chan heldResult)}
	return &stored{Service: NewService(NewExecutor(conn), client), t: t, conn: conn}
}

// total asks at now for a count over the board's last 30 days, with max_age unless it is
// negative.
func total(now time.Time, maxAge time.Duration) *insightsv1.QueryRequest {
	req := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("view")}.Build(),
			}.Build()},
		}.Build(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(now.Truncate(24*time.Hour).AddDate(0, 0, -30)), To: timestamppb.New(now),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		Timezone:    proto.String("UTC"),
	}.Build()
	if maxAge >= 0 {
		req.SetMaxAge(durationpb.New(maxAge))
	}
	return req
}

// topK asks for the last 30 days' top values of dimension.
func topK(now time.Time, dimension insightsv1.TopKQuery_Dimension) *insightsv1.QueryRequest {
	return askAt(now, insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
		TopK:        insightsv1.TopKQuery_builder{Dimension: dimension.Enum()}.Build(),
	}.Build())
}

type asking struct {
	t      *testing.T
	done   chan struct{}
	joined chan struct{}
	join   func()
	resp   *insightsv1.QueryResponse
	err    error
}

type askingKey struct{}

// joinHook tells an asking when its request first looks at the run it waits for.
type joinHook struct{}

func (joinHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (joinHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

func (joinHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		follows := slices.ContainsFunc(cmds, func(c redis.Cmder) bool { return strings.Contains(c.String(), "tile:end:") })
		if a, ok := ctx.Value(askingKey{}).(*asking); ok && follows {
			a.join()
		}
		return next(ctx, cmds)
	}
}

func (s *stored) ask(ctx context.Context, now time.Time, maxAge time.Duration) *asking {
	return s.askFor(ctx, now, total(now, maxAge))
}

func (s *stored) askFor(ctx context.Context, now time.Time, req *insightsv1.QueryRequest) *asking {
	a := &asking{t: s.t, done: make(chan struct{}), joined: make(chan struct{})}
	a.join = sync.OnceFunc(func() { close(a.joined) })
	ctx = context.WithValue(ctx, askingKey{}, a)
	go func() {
		defer close(a.done)
		a.resp, a.err = s.Query(ctx, "proj", req, now)
	}()
	return a
}

func (a *asking) wait() {
	a.t.Helper()
	select {
	case <-a.done:
	case <-time.After(10 * time.Second):
		a.t.Fatal("no answer")
	}
}

// joins waits until the request waits for another's run.
func (a *asking) joins() {
	a.t.Helper()
	select {
	case <-a.joined:
	case <-time.After(10 * time.Second):
		a.t.Fatal("it waits for no run")
	}
}

// want waits for the answer, which is value from a run for a request that came in at made.
func (a *asking) want(value float64, made time.Time) {
	a.t.Helper()
	a.wait()
	if a.err != nil {
		a.t.Fatal(a.err)
	}
	if got, at := a.resp.GetSegmentation().GetTotal(), a.resp.GetComputedAt().AsTime(); got != value || !at.Equal(made) {
		a.t.Fatalf("answer = %v made at %s, want %v made at %s", got, at, value, made)
	}
}

// runs waits for a query to start.
func (s *stored) runs() {
	s.t.Helper()
	select {
	case <-s.conn.started:
	case <-time.After(10 * time.Second):
		s.t.Fatal("no query started")
	}
}

func (s *stored) wantNoQuery() {
	s.t.Helper()
	select {
	case <-s.conn.started:
		s.t.Fatal("another query started")
	default:
	}
}

// answer has a viewer ask for a fresh answer at now, which is value. The service counts this
// run, and those after it, as p says.
func (s *stored) answer(p pace, value float64, now time.Time) {
	s.t.Helper()
	s.pace = p
	a := s.ask(s.t.Context(), now, 0)
	s.runs()
	s.conn.ends <- heldResult{value: value}
	a.want(value, now)
}

func (s *stored) state() tilecache.State {
	s.t.Helper()
	q, ok := tilecache.NewQuestion("proj", total(storedNow, 0), storedNow)
	if !ok {
		s.t.Fatal("the question is never stored")
	}
	st, err := s.tiles.Look(s.t.Context(), q, time.Time{})
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

// takeTheOnlyTurn has the project's queries wait until giveBack is called, but no longer than wait.
func (s *stored) takeTheOnlyTurn(wait time.Duration) (giveBack func()) {
	s.t.Helper()
	s.executor.ch.share = newShare(1)
	s.executor.ch.share.wait = wait
	_, giveBack, err := s.executor.ch.share.turn(s.t.Context(), "proj")
	if err != nil {
		s.t.Fatal(err)
	}
	return giveBack
}

func (s *stored) wantListed(want bool) {
	s.t.Helper()
	if got := s.state().Listed; got != want {
		s.t.Fatalf("on the cron's list = %t, want %t", got, want)
	}
}

func skipWithoutRedis(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
}

func TestQueryStoresASlowAnswer(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)

	s.answer(fastRuns, 1, storedNow)
	if st := s.state(); st.Answer != nil || st.Listed {
		t.Fatalf("a fast run left %+v", st)
	}

	s.answer(slowRuns, 2, storedNow)
	s.wantListed(false)
	s.ask(t.Context(), storedNow.Add(time.Hour), time.Hour).want(2, storedNow)
	s.wantNoQuery()

	// Old for an hour's max_age, not for a day's.
	later := storedNow.Add(time.Hour + time.Minute)
	s.ask(t.Context(), later, 24*time.Hour).want(2, storedNow)
	s.wantNoQuery()
	a := s.ask(t.Context(), later, time.Hour)
	s.runs()
	s.conn.ends <- heldResult{value: 3}
	a.want(3, later)

	// A fast run replaces a stored answer, so nobody sees older numbers than the last viewer.
	s.answer(fastRuns, 4, later.Add(time.Minute))
	s.ask(t.Context(), later.Add(time.Minute), time.Hour).want(4, later.Add(time.Minute))
	s.wantNoQuery()
}

// The board's range starts a day later from midnight on.
func TestYesterdaysAnswerIsOld(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	midnight := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	yesterday, today := midnight.Add(-time.Minute), midnight.Add(time.Minute)
	s.answer(slowRuns, 1, yesterday)

	s.ask(t.Context(), today, 24*time.Hour).want(1, yesterday)
	s.wantNoQuery()
	a := s.ask(t.Context(), today, time.Hour)
	s.runs()
	s.conn.ends <- heldResult{value: 2}
	a.want(2, today)
}

// ada is a result that reads as a user, and as a profile with a name.
var ada = heldResult{text: `{"name":"Ada"}`, value: 2}

// wantAda waits for the top users, which are ada with a profile.
func (a *asking) wantAda() {
	a.t.Helper()
	a.wait()
	got := a.resp.GetTopK().GetRows()
	if a.err != nil || len(got) != 1 || got[0].GetProfile().GetProperties().GetFields()["name"].GetStringValue() != "Ada" {
		a.t.Errorf("answer = %v, %v; want Ada with a profile", a.resp, a.err)
	}
}

// A viewer gets top users whose names couldn't be read. Nobody else does.
func TestTopUsersWithoutNamesAreNotStored(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = longRuns
	req := topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER)
	namesFail := func() {
		s.conn.ends <- heldResult{text: "ada", value: 1}
		s.conn.ends <- heldResult{err: errors.New("memory limit exceeded")}
	}
	wantNothingStored := func() {
		t.Helper()
		if keys := s.redis.Keys(t.Context(), "tile:answer:*").Val(); len(keys) > 0 {
			t.Errorf("stored %q", keys)
		}
	}

	a := s.askFor(t.Context(), storedNow, req)
	go namesFail()
	a.wait()
	if got := a.resp.GetTopK().GetRows(); a.err != nil || len(got) != 1 || got[0].GetDimensionValue() != "ada" {
		t.Errorf("answer = %v, %v", a.resp, a.err)
	}
	wantNothingStored()

	go namesFail()
	if outcome, _, err := s.Refresh(t.Context(), "proj", req, 1, storedNow); err != nil || outcome != OutcomeFailed {
		t.Errorf("Refresh = %v, %v; want failed", outcome, err)
	}
	wantNothingStored()

	// The next run reads the names, and is stored with them.
	go func() { s.conn.ends <- ada; s.conn.ends <- ada }()
	s.askFor(t.Context(), storedNow, req).wantAda()
	req.SetMaxAge(durationpb.New(time.Hour))
	s.askFor(t.Context(), storedNow, req).wantAda()
}

// When an answer lacks names, one of those waiting for it runs the question again for them all.
func TestThoseWaitingGetTopUsersWithNames(t *testing.T) {
	skipWithoutRedis(t)
	req := topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER)
	req.SetMaxAge(durationpb.New(time.Hour))
	question, _ := tilecache.NewQuestion("proj", req, storedNow)
	for name, run := range map[string]func(*stored){
		"a viewer's run": func(s *stored) { _, _ = s.Query(s.t.Context(), "proj", req, storedNow) },
		"the cron's run": func(s *stored) { _, _, _ = s.Refresh(s.t.Context(), "proj", req, 1, storedNow) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStored(t, testutil.SetupRedis(t).Client)
			s.pace = slowRuns
			if err := s.tiles.Add(t.Context(), question, storedNow); err != nil {
				t.Fatal(err)
			}
			go run(s)
			s.runs()
			waiting := []*asking{s.askFor(t.Context(), storedNow, req), s.askFor(t.Context(), storedNow, req)}
			for _, a := range waiting {
				a.joins()
			}
			s.conn.ends <- heldResult{text: "ada", value: 1}
			s.runs()
			s.conn.ends <- heldResult{err: errors.New("memory limit exceeded")}

			s.runs()
			time.Sleep(40 * follow)
			s.wantNoQuery()
			go func() {
				for {
					select {
					case s.conn.ends <- ada:
					case <-t.Context().Done():
						return
					}
				}
			}()
			for _, a := range waiting {
				a.wantAda()
			}
		})
	}
}

func TestQueryWithoutMaxAgeLeavesRedisAlone(t *testing.T) {
	skipWithoutRedis(t)
	client := testutil.SetupRedis(t).Client
	s := newStored(t, client)
	s.answer(longRuns, 1, storedNow)

	logs := captureLogs(t)
	commands := &countCommands{}
	client.AddHook(commands)
	s.Service = NewService(s.executor, client)
	s.pace = longRuns
	a := s.ask(t.Context(), storedNow, -1)
	s.runs()
	s.conn.ends <- heldResult{value: 2}
	a.wait()
	if a.err != nil || a.resp.GetSegmentation().GetTotal() != 2 || a.resp.HasComputedAt() {
		t.Errorf("answer = %v, %v", a.resp, a.err)
	}
	if commands.n != 0 || logs.Len() > 0 {
		t.Errorf("%d Redis commands, logs %q", commands.n, logs)
	}
	if got := s.state().Answer.GetSegmentation().GetTotal(); got != 1 {
		t.Errorf("stored answer = %v, want the 1 it was", got)
	}
}

type countCommands struct{ n int }

func (c *countCommands) DialHook(next redis.DialHook) redis.DialHook { return next }

func (c *countCommands) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		c.n++
		return next(ctx, cmd)
	}
}

func (c *countCommands) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		c.n += len(cmds)
		return next(ctx, cmds)
	}
}

func TestOneRunAnswersEveryoneWhoAsks(t *testing.T) {
	skipWithoutRedis(t)
	later := storedNow.Add(2 * time.Hour)
	// twoAsk has two requests ask at once for a question that was slow before.
	twoAsk := func(t *testing.T, ctx context.Context) (*stored, *asking, *asking) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.executor.ch.timeout = 2 * time.Second
		s.answer(slowRuns, 1, storedNow)
		first := s.ask(ctx, later, time.Hour)
		s.runs()
		second := s.ask(t.Context(), later, 0)
		second.joins()
		s.wantNoQuery()
		return s, first, second
	}

	t.Run("its answer", func(t *testing.T) {
		s, first, second := twoAsk(t, t.Context())
		s.conn.ends <- heldResult{value: 2}
		first.want(2, later)
		second.want(2, later)
		s.wantNoQuery()
	})
	t.Run("its error", func(t *testing.T) {
		s, first, second := twoAsk(t, t.Context())
		s.conn.ends <- heldResult{err: errors.New("memory limit exceeded")}
		first.wait()
		second.wait()
		if first.err == nil || second.err == nil || first.err.Error() != second.err.Error() {
			t.Errorf("errors = %v, %v", first.err, second.err)
		}
		s.wantNoQuery()
		if got := s.state().Answer.GetSegmentation().GetTotal(); got != 1 {
			t.Errorf("a failure replaced the stored answer with %v", got)
		}
	})
	// Running it again would only hit the limit again.
	for name, limit := range map[string]error{"too much memory": errTooMuchMemory, "too slow": errTooSlow} {
		t.Run(name, func(t *testing.T) {
			s, first, second := twoAsk(t, t.Context())
			if errors.Is(limit, errTooMuchMemory) {
				s.conn.ends <- heldResult{err: insightstest.ErrOverMemory}
			}
			first.wait()
			second.wait()
			if !errors.Is(first.err, limit) || !errors.Is(second.err, limit) {
				t.Errorf("errors = %v, %v; want %v", first.err, second.err, limit)
			}
			s.wantNoQuery()
		})
	}
	// Whoever waited may be on a server with a turn free, or have more time.
	t.Run("no turn", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(slowRuns, 1, storedNow)
		other := &stored{Service: NewService(NewExecutor(s.conn), s.redis), t: t, conn: s.conn}
		other.pace = slowRuns
		s.takeTheOnlyTurn(time.Second)
		first := s.ask(t.Context(), later, time.Hour)
		s.theLock()
		second := other.ask(t.Context(), later, 0)
		second.joins()
		first.wait()
		if !errors.Is(first.err, errTooManyQueries) {
			t.Errorf("error = %v, want %v", first.err, errTooManyQueries)
		}
		s.runs()
		s.conn.ends <- heldResult{value: 2}
		second.want(2, later)
		s.wantNoQuery()
	})
	t.Run("no time left", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(slowRuns, 1, storedNow)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		first := s.ask(ctx, later, time.Hour)
		s.runs()
		second := s.ask(t.Context(), later, 0)
		second.joins()
		first.wait()
		if !errors.Is(first.err, errOutOfTime) {
			t.Errorf("error = %v, want %v", first.err, errOutOfTime)
		}
		s.runs()
		s.conn.ends <- heldResult{value: 2}
		second.want(2, later)
		s.wantNoQuery()
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s, first, second := twoAsk(t, ctx)
		cancel()
		first.wait()
		if !errors.Is(first.err, context.Canceled) {
			t.Errorf("the canceled request's error = %v", first.err)
		}
		s.runs()
		s.conn.ends <- heldResult{value: 3}
		second.want(3, later)
	})
	t.Run("a fast answer", func(t *testing.T) {
		client := testutil.SetupRedis(t).Client
		s := newStored(t, client)
		s.answer(longRuns, 1, storedNow)
		client.Del(t.Context(), client.Keys(t.Context(), "tile:answer:*").Val()...)
		s.pace = fastRuns
		first := s.ask(t.Context(), later, time.Hour)
		s.runs()
		second := s.ask(t.Context(), later, time.Hour)
		second.joins()
		s.conn.ends <- heldResult{value: 2}
		first.want(2, later)
		second.want(2, later)
		s.wantNoQuery()
		s.wantLiveSoon()
	})
}

// wantLiveSoon checks that the stored answer is there only for those who waited for its run.
func (s *stored) wantLiveSoon() {
	s.t.Helper()
	keys := s.redis.Keys(s.t.Context(), "tile:answer:*").Val()
	if len(keys) != 1 {
		s.t.Fatalf("stored %q, want one answer", keys)
	}
	if ttl := s.redis.PTTL(s.t.Context(), keys[0]).Val(); ttl <= 0 || ttl > 10*time.Second {
		s.t.Errorf("the answer lives %s, want no more than 10s", ttl)
	}
}

// A tile whose query is fast stays live, however long the query waited for its turn.
func TestAFastQueryThatWaitedForItsTurn(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = pace{slow: time.Second, listed: time.Second, follow: follow, renew: tilecache.RenewEvery}
	giveBack := s.takeTheOnlyTurn(time.Minute)
	first := s.ask(t.Context(), storedNow, time.Hour)
	s.theLock()
	second := s.ask(t.Context(), storedNow, time.Hour)
	second.joins()
	giveBack()
	s.runs()
	s.conn.ends <- heldResult{value: 1}
	first.want(1, storedNow)
	second.want(1, storedNow)
	s.wantNoQuery()
	s.wantListed(false)
	s.wantLiveSoon()
}

// A request that waits for another's run hears in time that it takes too long.
func TestWaitingForARunEndsInTime(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.answer(slowRuns, 1, storedNow)
	later := storedNow.Add(2 * time.Hour)
	first := s.ask(t.Context(), later, 0)
	s.runs()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	second := s.ask(ctx, later, 0)
	second.wait()
	if !errors.Is(second.err, errOutOfTime) {
		t.Errorf("error = %v, want %v", second.err, errOutOfTime)
	}
	s.wantNoQuery()
	s.conn.ends <- heldResult{value: 2}
	first.want(2, later)
}

// When a question's first run is cut off, one of those waiting runs it and the others wait on.
func TestOneOfThoseWaitingTakesOver(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = slowRuns
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := s.ask(ctx, storedNow, time.Hour)
	s.runs()
	s.theLock()
	// Under fastRuns neither takes the lock late, as a run that proves slow does.
	waiting := &stored{Service: NewService(s.executor, s.redis), t: t, conn: s.conn}
	waiting.pace = fastRuns
	second, third := waiting.ask(t.Context(), storedNow, time.Hour), waiting.ask(t.Context(), storedNow, time.Hour)
	second.joins()
	third.joins()
	s.wantNoQuery()

	cancel()
	first.wait()
	s.runs()
	time.Sleep(40 * follow)
	s.wantNoQuery()
	s.conn.ends <- heldResult{value: 3}
	second.want(3, storedNow)
	third.want(3, storedNow)
	s.wantNoQuery()
}

func TestASlowRunIsSharedOnceItProvesSlow(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = pace{slow: 500 * time.Millisecond, listed: time.Hour, follow: follow, renew: tilecache.RenewEvery}
	first := s.ask(t.Context(), storedNow, time.Hour)
	second := s.ask(t.Context(), storedNow, time.Hour)
	s.runs()
	s.runs() // never been slow, so both run
	s.theLock()
	third := s.ask(t.Context(), storedNow, time.Hour)
	third.joins()
	s.wantNoQuery()
	s.conn.ends <- heldResult{value: 1}
	s.conn.ends <- heldResult{value: 1}
	for _, a := range []*asking{first, second, third} {
		a.want(1, storedNow)
	}
	s.wantNoQuery()
}

// theLock waits for a run to take its question's lock, and returns its key.
func (s *stored) theLock() string {
	s.t.Helper()
	for range 2000 {
		if keys := s.redis.Keys(s.t.Context(), "tile:lock:*").Val(); len(keys) == 1 {
			return keys[0]
		}
		time.Sleep(follow)
	}
	s.t.Fatal("no run took the lock")
	return ""
}

func TestARunRenewsItsLock(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = pace{listed: time.Hour, follow: follow, renew: follow}
	// The first run takes the lock once it proves slow. The second one starts with it, as the
	// cron's do.
	for range 2 {
		a := s.ask(t.Context(), storedNow, 0)
		s.runs()
		lock := s.theLock()
		s.redis.PExpire(t.Context(), lock, time.Second)
		for ttl := time.Second; ttl <= time.Second; ttl = s.redis.PTTL(t.Context(), lock).Val() {
			if ttl < 0 {
				t.Fatal("the lock ran out while its query ran")
			}
			time.Sleep(follow)
		}
		s.conn.ends <- heldResult{value: 1}
		a.want(1, storedNow)
	}
}

type panicConn struct{ driver.Conn }

func (panicConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	time.Sleep(50 * time.Millisecond) // for the run to take its lock
	panic("boom")
}

func TestAPanicStopsTheRenewal(t *testing.T) {
	skipWithoutRedis(t)
	s := &stored{Service: NewService(NewExecutor(panicConn{}), testutil.SetupRedis(t).Client), t: t}
	s.pace = pace{listed: time.Hour, follow: follow, renew: follow}
	func() {
		defer func() { _ = recover() }()
		_, _ = s.Query(t.Context(), "proj", total(storedNow, time.Hour), storedNow)
	}()
	lock := s.theLock()
	s.redis.PExpire(t.Context(), lock, 100*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	if n := s.redis.Exists(t.Context(), lock).Val(); n != 0 {
		t.Error("the lock of a run that panicked is still renewed")
	}
}

func TestWhatPutsATileOnTheCronsList(t *testing.T) {
	skipWithoutRedis(t)
	t.Run("one long run", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(slowRuns, 1, storedNow)
		s.wantListed(false)
		s.answer(longRuns, 1, storedNow)
		s.wantListed(true)

		// Neither a stored answer nor a fast run takes it off.
		s.ask(t.Context(), storedNow, time.Hour).want(1, storedNow)
		s.answer(fastRuns, 2, storedNow)
		s.wantListed(true)
	})
	t.Run("a long run its viewer left", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		for _, p := range []pace{slowRuns, longRuns} {
			s.pace = p
			ctx, cancel := context.WithCancel(t.Context())
			a := s.ask(ctx, storedNow, time.Hour)
			s.runs()
			cancel()
			a.wait()
			s.wantListed(p == longRuns)
			if st := s.state(); st.Answer != nil || !st.Run.IsZero() {
				t.Errorf("a canceled run left %+v", st)
			}
		}
	})
	t.Run("a run past its time limit", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.executor.ch.timeout = 50 * time.Millisecond
		s.pace = longRuns
		a := s.ask(t.Context(), storedNow, time.Hour)
		a.wait()
		if !errors.Is(a.err, errTooSlow) {
			t.Fatalf("error = %v, want %v", a.err, errTooSlow)
		}
		s.wantListed(true)
	})
	// The cron waits for no one and gives it more time, so there these may finish.
	t.Run("a run that got no turn", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.pace = slowRuns
		s.takeTheOnlyTurn(50 * time.Millisecond)
		a := s.ask(t.Context(), storedNow, time.Hour)
		a.wait()
		if !errors.Is(a.err, errTooManyQueries) {
			t.Fatalf("error = %v, want %v", a.err, errTooManyQueries)
		}
		s.wantListed(true)
	})
	t.Run("a run its request had no time for", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.pace = slowRuns
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		a := s.ask(ctx, storedNow, time.Hour)
		a.wait()
		if !errors.Is(a.err, errOutOfTime) {
			t.Fatalf("error = %v, want %v", a.err, errOutOfTime)
		}
		s.wantListed(true)
	})
	t.Run("not a wait its viewer left", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.pace = pace{listed: 100 * time.Millisecond, follow: follow, renew: tilecache.RenewEvery}
		s.takeTheOnlyTurn(time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		a := s.ask(ctx, storedNow, time.Hour)
		time.Sleep(200 * time.Millisecond)
		cancel()
		a.wait()
		s.wantListed(false)
	})
	t.Run("a run past its memory limit", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.pace = longRuns
		a := s.ask(t.Context(), storedNow, time.Hour)
		s.conn.ends <- heldResult{err: insightstest.ErrOverMemory}
		a.wait()
		if !errors.Is(a.err, errTooMuchMemory) {
			t.Fatalf("error = %v, want %v", a.err, errTooMuchMemory)
		}
		s.wantListed(false)
	})
	t.Run("a view counts from when it was asked", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(longRuns, 1, storedNow)
		viewed := storedNow.Add(time.Hour)
		s.ask(t.Context(), viewed, 24*time.Hour).want(1, storedNow)
		list, err := s.tiles.List(t.Context(), []string{"proj"}, viewed)
		if err != nil || len(list["proj"]) != 1 || !list["proj"][0].Viewed.Equal(viewed) {
			t.Errorf("list = %v, %v; want one viewed at %s", list, err, viewed)
		}
	})
}

// A run that read a person's events before they were erased can't store them afterwards.
func TestAnErasureDuringARun(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.pace = slowRuns
	a := s.ask(t.Context(), storedNow, time.Hour)
	s.runs()
	if err := s.tiles.Erase(t.Context(), "proj"); err != nil {
		t.Fatal(err)
	}
	s.conn.ends <- heldResult{value: 1}
	a.want(1, storedNow)
	if st := s.state(); st.Answer != nil || !st.Run.IsZero() {
		t.Errorf("the run left %+v", st)
	}
}

func TestWhatIsNeverStoredStillSaysWhenItRan(t *testing.T) {
	skipWithoutRedis(t)
	client := testutil.SetupRedis(t).Client
	s := newStored(t, client)
	s.pace = longRuns
	req := total(storedNow, time.Hour)
	req.GetTimeRange().SetFrom(timestamppb.New(storedNow.Add(-24 * time.Hour)))
	a := s.askFor(t.Context(), storedNow, req)
	s.runs()
	s.conn.ends <- heldResult{value: 1}
	a.want(1, storedNow)
	if keys := client.Keys(t.Context(), "*").Val(); len(keys) > 0 {
		t.Errorf("Redis holds %q", keys)
	}
}

func TestQueryWithRedisDown(t *testing.T) {
	logs := captureLogs(t)
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })

	s := newStored(t, client)
	a := s.ask(t.Context(), storedNow, time.Hour)
	s.runs()
	s.conn.ends <- heldResult{value: 1}
	a.want(1, storedNow)
	if out := logs.String(); strings.Count(out, "\n") != 1 || !strings.Contains(out, "level=WARN") {
		t.Errorf("logs = %q, want one warning", out)
	}
}

func TestRedisGoesAwayDuringARun(t *testing.T) {
	skipWithoutRedis(t)
	client := redis.NewClient(testutil.SetupRedis(t).Client.Options())
	s := newStored(t, client)
	s.pace = slowRuns
	a := s.ask(t.Context(), storedNow, time.Hour)
	s.runs()
	_ = client.Close()
	s.conn.ends <- heldResult{value: 1}
	a.want(1, storedNow)
}

func TestRefresh(t *testing.T) {
	skipWithoutRedis(t)
	later := storedNow.Add(2 * time.Hour)
	for _, tc := range []struct {
		name   string
		runs   pace
		end    heldResult
		want   Outcome
		answer float64 // the stored one afterwards, 0 for none
		listed bool
	}{
		{name: "slow", runs: slowRuns, end: heldResult{value: 2}, want: OutcomeStored, answer: 2, listed: true},
		{name: "fast", runs: fastRuns, end: heldResult{value: 2}, want: OutcomeFast},
		{name: "failed", runs: slowRuns, end: heldResult{err: errors.New("connection refused")}, want: OutcomeFailed, answer: 1, listed: true},
		{name: "too much memory", runs: slowRuns, end: heldResult{err: insightstest.ErrOverMemory}, want: OutcomeCutOff, answer: 1, listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStored(t, testutil.SetupRedis(t).Client)
			s.answer(longRuns, 1, storedNow)
			s.pace = tc.runs
			go func() { s.conn.ends <- tc.end }()
			outcome, took, err := s.Refresh(t.Context(), "proj", total(later, -1), 1, later)
			if err != nil || outcome != tc.want || took <= 0 {
				t.Fatalf("Refresh = %v, %s, %v; want %v", outcome, took, err, tc.want)
			}
			if st := s.state(); st.Answer.GetSegmentation().GetTotal() != tc.answer || st.Listed != tc.listed || !st.Run.IsZero() {
				t.Errorf("state = %+v", st)
			}
			list, err := s.tiles.List(t.Context(), []string{"proj"}, later)
			if err != nil || tc.listed && !list["proj"][0].Viewed.Equal(storedNow) {
				t.Errorf("list = %v, %v; want it viewed at %s, since the cron's run is no view", list, err, storedNow)
			}
		})
	}

	t.Run("while a viewer runs it", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(longRuns, 1, storedNow)
		a := s.ask(t.Context(), later, 0)
		s.runs()
		if outcome, took, err := s.Refresh(t.Context(), "proj", total(later, -1), 1, later); err != nil || outcome != OutcomeBusy || took != 0 {
			t.Errorf("Refresh = %v, %s, %v; want busy", outcome, took, err)
		}
		s.wantNoQuery()
		s.conn.ends <- heldResult{value: 2}
		a.want(2, later)
	})
	// The cron has a quarter of the cores, so a viewer doesn't get its error.
	t.Run("failed while a viewer waits", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(longRuns, 1, storedNow)
		go func() { _, _, _ = s.Refresh(t.Context(), "proj", total(later, -1), 1, later) }()
		s.runs()
		a := s.ask(t.Context(), later, time.Hour)
		a.joins()
		s.conn.ends <- heldResult{err: errors.New("memory limit exceeded")}
		s.runs()
		s.conn.ends <- heldResult{value: 2}
		a.want(2, later)
	})
	t.Run("during an erasure", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(longRuns, 1, storedNow)
		refresh := func(value float64, want Outcome, during func()) float64 {
			t.Helper()
			go func() {
				<-s.conn.started
				during()
				s.conn.ends <- heldResult{value: value}
			}()
			if outcome, _, err := s.Refresh(t.Context(), "proj", total(later, -1), 1, later); err != nil || outcome != want {
				t.Fatalf("Refresh = %v, %v; want %v", outcome, err, want)
			}
			return s.state().Answer.GetSegmentation().GetTotal()
		}
		if got := refresh(2, OutcomeErased, func() { _ = s.tiles.Erase(context.Background(), "proj") }); got != 1 {
			t.Errorf("stored answer = %v, want the 1 it was: the run started before the erasure", got)
		}
		if got := refresh(3, OutcomeStored, func() {}); got != 3 {
			t.Errorf("stored answer = %v, want the next run's 3", got)
		}
	})
	t.Run("one query at a time", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		funnel := askAt(later, insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
			Events:      eventQueries("view", "buy"), IncludeStepTiming: proto.Bool(true),
		}.Build())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, _ = s.Refresh(t.Context(), "proj", funnel, 1, later)
		}()
		s.runs()
		time.Sleep(40 * follow)
		s.wantNoQuery()
		s.conn.ends <- heldResult{err: errors.New("enough")}
		<-done
		s.wantNoQuery() // nor after a failed one
	})
	t.Run("too big to store", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.pace = slowRuns
		go func() { s.conn.ends <- heldResult{text: strings.Repeat("x", 256<<10)} }()
		if outcome, _, err := s.Refresh(t.Context(), "proj", topK(later, insightsv1.TopKQuery_DIMENSION_EVENT_KIND), 1, later); err != nil || outcome != OutcomeTooBig {
			t.Errorf("Refresh = %v, %v; want too big", outcome, err)
		}
	})
	t.Run("out of time", func(t *testing.T) {
		s := newStored(t, testutil.SetupRedis(t).Client)
		s.answer(longRuns, 1, storedNow)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-s.conn.started
			cancel()
		}()
		if outcome, _, err := s.Refresh(ctx, "proj", total(later, -1), 1, later); err != nil || outcome != OutcomeCutOff {
			t.Errorf("Refresh = %v, %v; want cut off", outcome, err)
		}
		if st := s.state(); st.Answer.GetSegmentation().GetTotal() != 1 || !st.Run.IsZero() {
			t.Errorf("state = %+v", st)
		}
	})
}

func TestAnAnswerTooBigToStore(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.answer(longRuns, 1, storedNow)
	s.wantListed(true)

	a := &asked{svc: s.Service, executor: s.executor, projectID: "proj", now: storedNow, since: time.Now()}
	a.question, _ = tilecache.NewQuestion("proj", total(storedNow, 0), storedNow)
	big := insightsv1.QueryResponse_builder{TopK: insightsv1.TopKResult_builder{
		Rows: []*insightsv1.TopKRow{insightsv1.TopKRow_builder{DimensionValue: proto.String(strings.Repeat("x", 256<<10))}.Build()},
	}.Build()}.Build()
	end, err := a.record(t.Context(), s.state(), ran{resp: big, took: time.Second}, false)
	if err != nil || end != tilecache.EndNotStored {
		t.Fatalf("record = %q, %v", end, err)
	}
	if st := s.state(); !reflect.DeepEqual(st, tilecache.State{}) {
		t.Errorf("state = %+v, want nothing stored and off the list", st)
	}
}
