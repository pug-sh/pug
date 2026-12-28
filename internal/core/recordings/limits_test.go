package recordings_test

import (
	"context"
	"reflect"
	"strconv"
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

// Redis drops a counter once its period has ended, so the period has to hold now.
var (
	today  = time.Now().UTC().Truncate(24 * time.Hour)
	period = mustPeriod(today.AddDate(0, 0, -10), today.AddDate(0, 0, 20))
)

func mustPeriod(start, end time.Time) recordings.Period {
	p, err := recordings.NewPeriod(start, end)
	if err != nil {
		panic(err)
	}
	return p
}

func countInput(session, stream string, seq uint32, span time.Duration) recordings.CountInput {
	return recordings.CountInput{
		ProjectID:    "proj1",
		OrgID:        "org1",
		SessionID:    uid(session),
		StreamID:     uid(stream),
		Seq:          seq,
		SessionStart: today,
		Span:         span,
		MinDuration:  10 * time.Second,
		ProjectCap:   new(int64(100)),
		Period:       period,
		ClientIP:     "203.0.113.7",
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
		ProjectID: "proj1", OrgID: "org1", ProjectCap: new(int64(1)), Period: period,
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
		ProjectID: "proj1", OrgID: "org1", ProjectCap: new(int64(2)), Period: period,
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
	capped.ProjectCap = new(int64(1))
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
	other.ProjectCap = nil // the org's limit alone holds it back
	if got, want := mustCount(t, f.limits, other), recordings.Refused; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	orgLimit = 2
	if got, want := mustCount(t, f.limits, other), recordings.Counted; !reflect.DeepEqual(got, want) {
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
	in.ProjectCap = new(int64(1))
	if got, want := mustCount(t, f.limits, in), recordings.Counted; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// What `pug cron recordings` would have written for that chunk.
	row := chunkAt("s1", "t1", 0, today)
	row.Counted = 1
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
	fresh.ProjectCap = new(int64(1))
	// the counter came back as 1
	if got, want := mustCount(t, f.limits, fresh), recordings.Refused; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	project, org, err := recordings.ReadCountedSessions(ctx, f.ch.Conn, "proj1", "org1", period.Start(), period.End())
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

// Two projects of an org can record the same session id. Count takes them as two
// recordings, so a rebuilt org counter must too.
func TestReadCountedSessionsTellsProjectsApart(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	one, two := chunkAt("s1", "t1", 0, today), chunkAt("s1", "t1", 0, today)
	two.ProjectID = "proj2"
	one.Counted, two.Counted = 1, 1
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{one, two}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	project, org, err := recordings.ReadCountedSessions(ctx, ch.Conn, "proj1", "org1", period.Start(), period.End())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if project != 1 || org != 2 {
		t.Fatalf("counted %d for the project and %d for the org, want 1 and 2", project, org)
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

	budget := recordings.ProjectByteBudget("proj1", 100) // 24 MiB
	_, ok, err := f.limits.AddBytes(ctx, budget, 15<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("want true: ok")
	}
	_, ok, err = f.limits.AddBytes(ctx, budget, 15<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatalf("want false: ok")
	}
}

func orgCounterKey() string {
	return "rec:count:o:org1:" + strconv.FormatInt(period.Start().Unix(), 10)
}
func countedMarkKey(s string) string { return "rec:counted:proj1:" + uid(s) }

func mustUsed(t *testing.T, l *recordings.Limits) (project, org int64) {
	t.Helper()
	project, org, err := l.Used(context.Background(), "proj1", "org1", period)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return project, org
}

// A count that fails part way must leave no counted mark: its retry would read the
// mark as its own and answer Counted without ever incrementing the counters.
func TestFailedCountLeavesNoMark(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()
	in := countInput("s1", "t1", 0, 15*time.Second)

	// The org counter holds a list, so incrementing it fails.
	if err := f.rd.Client.RPush(ctx, orgCounterKey(), "x").Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := f.limits.Count(ctx, in); err == nil {
		t.Fatal("counted past a counter that can't be incremented")
	}
	if n := f.rd.Client.Exists(ctx, countedMarkKey("s1")).Val(); n != 0 {
		t.Fatal("the counted mark stayed behind the failed count")
	}

	if err := f.rd.Client.Del(ctx, orgCounterKey()).Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := mustCount(t, f.limits, in); got != recordings.Counted {
		t.Fatalf("retry: got %v, want Counted", got)
	}
	if project, org := mustUsed(t, f.limits); project != 1 || org != 1 {
		t.Fatalf("used = %d, %d, want 1, 1", project, org)
	}
}

// A chunk counted but then never stored gives its count back, so the session
// neither holds a cap slot nor goes unmetered, and its retry counts again.
func TestReleaseGivesTheCountBack(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()
	in := countInput("s1", "t1", 0, 15*time.Second)

	if got := mustCount(t, f.limits, in); got != recordings.Counted {
		t.Fatalf("got %v, want Counted", got)
	}
	if err := f.limits.Release(ctx, in); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if project, org := mustUsed(t, f.limits); project != 0 || org != 0 {
		t.Fatalf("used = %d, %d after the release, want 0, 0", project, org)
	}
	if n := f.rd.Client.Exists(ctx, countedMarkKey("s1")).Val(); n != 0 {
		t.Fatal("the counted mark stayed after the release")
	}

	if got := mustCount(t, f.limits, in); got != recordings.Counted {
		t.Fatalf("retry: got %v, want Counted", got)
	}
	// A chunk that doesn't hold the mark has nothing to give back.
	if err := f.limits.Release(ctx, countInput("s1", "t2", 3, 20*time.Second)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if project, org := mustUsed(t, f.limits); project != 1 || org != 1 {
		t.Fatalf("used = %d, %d, want 1, 1", project, org)
	}
}

func TestReturnedBytesFreeTheBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	ctx := context.Background()

	budget := recordings.ProjectByteBudget("proj1", 100) // 24 MiB
	r, within, err := f.limits.AddBytes(ctx, budget, 15<<20)
	if err != nil || !within {
		t.Fatalf("first add: within %v, err %v", within, err)
	}
	if err := f.limits.ReturnBytes(ctx, r); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, within, err := f.limits.AddBytes(ctx, budget, 15<<20); err != nil || !within {
		t.Fatalf("after the return: within %v, err %v", within, err)
	}
}

// The brake refuses a new session from an IP past its hourly count, and only from
// that IP: another address, or none (behind no proxy), still counts.
func TestPerIPBrakeRefusesOnlyThatAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis and ClickHouse")
	}
	f := newLimits(t)
	recordings.SetPerIP(f.limits, 2)
	from := func(session, ip string) recordings.CountInput {
		in := countInput(session, "t1", 0, 15*time.Second)
		in.ClientIP = ip
		return in
	}
	for _, s := range []string{"s1", "s2"} {
		if got := mustCount(t, f.limits, from(s, "203.0.113.7")); got != recordings.Counted {
			t.Fatalf("%s: got %v, want Counted", s, got)
		}
	}
	if got := mustCount(t, f.limits, from("s3", "203.0.113.7")); got != recordings.Refused {
		t.Fatalf("third session from the address: got %v, want Refused", got)
	}
	if got := mustCount(t, f.limits, from("s3", "198.51.100.9")); got != recordings.Counted {
		t.Fatalf("from another address: got %v, want Counted", got)
	}
	if got := mustCount(t, f.limits, from("s4", "")); got != recordings.Counted {
		t.Fatalf("with no address: got %v, want Counted", got)
	}
}
