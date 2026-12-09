package recordings_test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/testutil"
)

type limitsFixture struct {
	limits *recordings.Limits
	ch     *testutil.TestClickHouse
	rd     *testutil.TestRedis
}

func newLimits(t *testing.T) *limitsFixture {
	t.Helper()
	rd := testutil.SetupRedis(t)
	ch := testutil.SetupClickHouse(t)
	return &limitsFixture{
		limits: recordings.NewLimits(rd.Client, ch.Conn, cookieless.New(rd.Client), time.Now),
		ch:     ch,
		rd:     rd,
	}
}

var period = recordings.Period{
	Start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	End:   time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
}

func countInput(session, stream string, seq uint32, span time.Duration) recordings.CountInput {
	return recordings.CountInput{
		ProjectID:   "proj1",
		OrgID:       "org1",
		SessionID:   uid(session),
		StreamID:    uid(stream),
		Seq:         seq,
		Span:        span,
		MinDuration: 10 * time.Second,
		ProjectCap:  100,
		Period:      period,
		ClientIP:    "203.0.113.7",
	}
}

func mustCount(t *testing.T, l *recordings.Limits, in recordings.CountInput) recordings.CountResult {
	t.Helper()
	got, err := l.Count(context.Background(), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return got
}

func TestShortSpanIsNotCountedYet(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	if got, want := mustCount(t, f.limits, countInput("s1", "t1", 0, 9*time.Second)), recordings.NotYet; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := mustCount(t, f.limits, countInput("s1", "t1", 1, 10*time.Second)), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRetryOfCountingChunkCountsAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	in := countInput("s1", "t1", 7, 15*time.Second)
	if got, want := mustCount(t, f.limits, in), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// the same stream and seq, re-sent
	if got, want := mustCount(t, f.limits, in), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	in.Seq = 8
	// a later chunk of a counted session
	if got, want := mustCount(t, f.limits, in), recordings.NotYet; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	reached, err := f.limits.Reached(context.Background(), recordings.CountInput{
		ProjectID: "proj1", OrgID: "org1", ProjectCap: 1, Period: period,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// one session counted, not two
	if !reached {
		t.Fatalf("want true: reached")
	}
}

func TestConcurrentCrossingIncrementsOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		counted int
	)
	for _, stream := range []string{"tabA", "tabB", "tabC"} {
		wg.Go(func() {
			got, err := f.limits.Count(context.Background(), countInput("s1", stream, 0, 12*time.Second))
			if err == nil && got == recordings.Counted {
				mu.Lock()
				counted++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if got, want := counted, 1; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	reached, err := f.limits.Reached(context.Background(), recordings.CountInput{
		ProjectID: "proj1", OrgID: "org1", ProjectCap: 2, Period: period,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// one increment, so a cap of 2 still has room
	if reached {
		t.Fatalf("want false: reached")
	}
}

func TestCapAndOrgLimitRefuseNewSessionsOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)

	capped := countInput("s1", "t1", 0, 12*time.Second)
	capped.ProjectCap = 1
	if got, want := mustCount(t, f.limits, capped), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	second := capped
	second.SessionID = uid("s2")
	if got, want := mustCount(t, f.limits, second), recordings.Refused; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	later := capped
	later.Seq = 1
	// s1 keeps recording, uncounted
	if got, want := mustCount(t, f.limits, later), recordings.NotYet; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	orgLimit := int64(1)
	other := countInput("s3", "t1", 0, 12*time.Second)
	other.ProjectID = "proj2" // another project of the same org
	other.OrgLimit = &orgLimit
	if got, want := mustCount(t, f.limits, other), recordings.Refused; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCountAfterRedisFlushKeepsCountedSessionsAndRebuildsTheCounter(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()

	in := countInput("s1", "t1", 0, 12*time.Second)
	in.ProjectCap = 1
	if got, want := mustCount(t, f.limits, in), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// What the index worker would have written for that chunk.
	row := chunk("s1", "t1", 0)
	row.Counted = 1
	row.SessionDay = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	if err := recordings.InsertChunks(ctx, f.ch.Conn, []recordings.ChunkRow{row}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := f.rd.Client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	in.Seq = 1
	// still counted, not counted again
	if got, want := mustCount(t, f.limits, in), recordings.NotYet; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	fresh := countInput("s2", "t1", 0, 12*time.Second)
	fresh.ProjectCap = 1
	// the counter came back as 1
	if got, want := mustCount(t, f.limits, fresh), recordings.Refused; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	project, org, err := recordings.ReadCountedSessions(ctx, f.ch.Conn, "proj1", "org1", period.Start, period.End)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := project, int64(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := org, int64(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFirstMomentKeepsTheFirstSet(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()
	first := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	got, err := f.limits.FirstMoment(ctx, "proj1", uid("s1"), first)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Equal(first) {
		t.Fatalf("want true: got.Equal(first)")
	}

	got, err = f.limits.FirstMoment(ctx, "proj1", uid("s1"), first.Add(5*time.Minute)) // another tab's later chunk
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Equal(first) {
		t.Fatalf("want true: got.Equal(first)")
	}
}

func TestByteBudgetRefusesPastTheDailyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()

	ok, err := f.limits.AddBytes(ctx, "proj1", 600, 1000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("want true: ok")
	}
	ok, err = f.limits.AddBytes(ctx, "proj1", 600, 1000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatalf("want false: ok")
	}
}
