package cookieless

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/pug-sh/pug/internal/testutil"
)

// budgetResolver is a resolver on a fixed clock whose projects may each start
// budget new sessions a day.
func budgetResolver(rdb redis.Cmdable, budget uint64, now time.Time) *Resolver {
	r := New(rdb, Config{NewSessionsPerDay: budget})
	r.now = func() time.Time { return now }
	return r
}

// Past its budget for the day, a project's new visitor gets the visitor-day
// fallback session, and no session key is stored for them.
func TestSessionID_OverBudgetUsesTheFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := context.Background()
	base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	r := budgetResolver(rd.Client, 2, base)

	for _, v := range []string{"a", "b"} {
		if _, degraded := r.SessionID(ctx, "p1", IDPrefix+v, "20260720", base); degraded != DegradeNone {
			t.Fatalf("new visitor %s within the budget: degraded %q, want none", v, degraded)
		}
	}
	sid, degraded := r.SessionID(ctx, "p1", IDPrefix+"c", "20260720", base)
	if degraded != DegradeOverBudget {
		t.Fatalf("third new visitor on a budget of 2: degraded %q, want %q", degraded, DegradeOverBudget)
	}
	if want := r.fallbackSessionID(IDPrefix+"c", "20260720"); sid != want {
		t.Errorf("session %q, want the visitor-day fallback %q", sid, want)
	}
	if n, err := rd.Client.Exists(ctx, sessKeyPrefix+"p1:"+IDPrefix+"c").Result(); err != nil || n != 0 {
		t.Errorf("session key stored for the visitor over budget: exists = %d, err %v; want none", n, err)
	}
	if again, _ := r.SessionID(ctx, "p1", IDPrefix+"c", "20260720", base.Add(2*time.Hour)); again != sid {
		t.Errorf("the visitor's later event: session %q, want the same day session %q", again, sid)
	}
}

// Only a session key that doesn't exist yet spends the budget: a live visitor's
// events, and a new session over a key that outlived its inactivity window, don't.
func TestSessionID_BudgetCountsOnlyNewSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := context.Background()
	base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	r := budgetResolver(rd.Client, 1, base)
	const visitor = IDPrefix + "a"

	first, degraded := r.SessionID(ctx, "p1", visitor, "20260720", base)
	if degraded != DegradeNone {
		t.Fatalf("first new visitor: degraded %q, want none", degraded)
	}
	for _, gap := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
		if sid, degraded := r.SessionID(ctx, "p1", visitor, "20260720", base.Add(gap)); sid != first || degraded != DegradeNone {
			t.Errorf("event %v later: session %q (degraded %q), want %q kept", gap, sid, degraded, first)
		}
	}
	later, degraded := r.SessionID(ctx, "p1", visitor, "20260720", base.Add(time.Hour))
	if degraded != DegradeNone || later == first {
		t.Errorf("after 40 idle minutes: session %q (degraded %q), want a new session, not degraded", later, degraded)
	}
	if _, degraded := r.SessionID(ctx, "p1", IDPrefix+"b", "20260720", base.Add(time.Hour)); degraded != DegradeOverBudget {
		t.Errorf("second new visitor on a budget of 1: degraded %q, want %q", degraded, DegradeOverBudget)
	}
}

// Each project has its own budget for each day, and the count of a day expires.
func TestSessionID_BudgetIsPerProjectAndDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := context.Background()
	base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	r := budgetResolver(rd.Client, 1, base)

	for _, c := range []struct {
		project, visitor string
		day              Day
		occur            time.Time
		want             DegradeReason
	}{
		{"p1", "a", "20260720", base, DegradeNone},
		{"p2", "a", "20260720", base, DegradeNone},
		{"p1", "b", "20260719", base.Add(-24 * time.Hour), DegradeNone},
		{"p1", "c", "20260720", base, DegradeOverBudget},
		{"p1", "d", "20260719", base.Add(-24 * time.Hour), DegradeOverBudget},
	} {
		if _, degraded := r.SessionID(ctx, c.project, IDPrefix+c.visitor, c.day, c.occur); degraded != c.want {
			t.Errorf("%s visitor %s on %s: degraded %q, want %q", c.project, c.visitor, c.day, degraded, c.want)
		}
	}
	ttl, err := rd.Client.TTL(ctx, "cookieless:budget:p1:20260720").Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= 0 || ttl > 48*time.Hour {
		t.Errorf("the day's count expires in %v, want within 48h", ttl)
	}
}

// When the day's count can't be raised, no session key is written either.
func TestSessionID_BudgetFailureUsesTheFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := context.Background()
	base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	r := budgetResolver(rd.Client, 10, base)
	// INCR refuses a value that isn't an integer.
	if err := rd.Client.Set(ctx, "cookieless:budget:p1:20260720", "x", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}

	sid, degraded := r.SessionID(ctx, "p1", IDPrefix+"a", "20260720", base)
	if degraded != DegradeBudgetFailed {
		t.Fatalf("degraded %q, want %q", degraded, DegradeBudgetFailed)
	}
	if want := r.fallbackSessionID(IDPrefix+"a", "20260720"); sid != want {
		t.Errorf("session %q, want the visitor-day fallback %q", sid, want)
	}
	if n, err := rd.Client.Exists(ctx, sessKeyPrefix+"p1:"+IDPrefix+"a").Result(); err != nil || n != 0 {
		t.Errorf("session key stored: exists = %d, err %v; want none", n, err)
	}
}

// A project past its budget is a limit, not a fault: one warning a minute,
// never an error.
func TestSessionID_OverBudgetIsLoggedOnceAsAWarning(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := context.Background()
	base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	r := budgetResolver(rd.Client, 1, base)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, v := range []string{"a", "b", "c", "d"} {
		r.SessionID(ctx, "p1", IDPrefix+v, "20260720", base)
	}

	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Errorf("logged %d warnings for 3 visitors over budget, want 1:\n%s", got, buf.String())
	}
	if strings.Contains(buf.String(), "level=ERROR") {
		t.Errorf("over budget logged an error:\n%s", buf.String())
	}
}
