package recordings_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
	return got
}

func TestShortSpanIsNotCountedYet(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	require.Equal(t, recordings.NotYet, mustCount(t, f.limits, countInput("s1", "t1", 0, 9*time.Second)))
	require.Equal(t, recordings.Counted, mustCount(t, f.limits, countInput("s1", "t1", 1, 10*time.Second)))
}

func TestRetryOfCountingChunkCountsAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	in := countInput("s1", "t1", 7, 15*time.Second)
	require.Equal(t, recordings.Counted, mustCount(t, f.limits, in))
	require.Equal(t, recordings.Counted, mustCount(t, f.limits, in)) // the same stream and seq, re-sent

	in.Seq = 8
	require.Equal(t, recordings.NotYet, mustCount(t, f.limits, in)) // a later chunk of a counted session

	reached, err := f.limits.Reached(context.Background(), recordings.CountInput{
		ProjectID: "proj1", OrgID: "org1", ProjectCap: 1, Period: period,
	})
	require.NoError(t, err)
	require.True(t, reached) // one session counted, not two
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
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := f.limits.Count(context.Background(), countInput("s1", stream, 0, 12*time.Second))
			if err == nil && got == recordings.Counted {
				mu.Lock()
				counted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, counted)

	reached, err := f.limits.Reached(context.Background(), recordings.CountInput{
		ProjectID: "proj1", OrgID: "org1", ProjectCap: 2, Period: period,
	})
	require.NoError(t, err)
	require.False(t, reached) // one increment, so a cap of 2 still has room
}

func TestCapAndOrgLimitRefuseNewSessionsOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)

	capped := countInput("s1", "t1", 0, 12*time.Second)
	capped.ProjectCap = 1
	require.Equal(t, recordings.Counted, mustCount(t, f.limits, capped))

	second := capped
	second.SessionID = uid("s2")
	require.Equal(t, recordings.Refused, mustCount(t, f.limits, second))

	later := capped
	later.Seq = 1
	require.Equal(t, recordings.NotYet, mustCount(t, f.limits, later)) // s1 keeps recording, uncounted

	orgLimit := int64(1)
	other := countInput("s3", "t1", 0, 12*time.Second)
	other.ProjectID = "proj2" // another project of the same org
	other.OrgLimit = &orgLimit
	require.Equal(t, recordings.Refused, mustCount(t, f.limits, other))
}

func TestCountAfterRedisFlushKeepsCountedSessionsAndRebuildsTheCounter(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()

	in := countInput("s1", "t1", 0, 12*time.Second)
	in.ProjectCap = 1
	require.Equal(t, recordings.Counted, mustCount(t, f.limits, in))
	// What the index worker would have written for that chunk.
	row := chunk("s1", "t1", 0)
	row.Counted = 1
	row.SessionDay = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	require.NoError(t, recordings.InsertChunks(ctx, f.ch.Conn, []recordings.ChunkRow{row}))

	require.NoError(t, f.rd.Client.FlushDB(ctx).Err())

	in.Seq = 1
	require.Equal(t, recordings.NotYet, mustCount(t, f.limits, in)) // still counted, not counted again

	fresh := countInput("s2", "t1", 0, 12*time.Second)
	fresh.ProjectCap = 1
	require.Equal(t, recordings.Refused, mustCount(t, f.limits, fresh)) // the counter came back as 1

	project, org, err := recordings.ReadCountedSessions(ctx, f.ch.Conn, "proj1", "org1", period.Start, period.End)
	require.NoError(t, err)
	require.Equal(t, int64(1), project)
	require.Equal(t, int64(1), org)
}

func TestFirstMomentKeepsTheFirstSet(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()
	first := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	got, err := f.limits.FirstMoment(ctx, "proj1", uid("s1"), first)
	require.NoError(t, err)
	require.True(t, got.Equal(first))

	got, err = f.limits.FirstMoment(ctx, "proj1", uid("s1"), first.Add(5*time.Minute)) // another tab's later chunk
	require.NoError(t, err)
	require.True(t, got.Equal(first))
}

func TestByteBudgetRefusesPastTheDailyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()

	ok, err := f.limits.AddBytes(ctx, "proj1", 600, 1000)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = f.limits.AddBytes(ctx, "proj1", 600, 1000)
	require.NoError(t, err)
	require.False(t, ok)
}
