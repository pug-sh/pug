package cookieless

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/pug-sh/pug/internal/testutil"
)

// RunningSession says which visit a passive event falls into. Asking changes nothing: it starts no visit, and one that runs
// is over half an hour after its last active event, whatever was asked about in between.
func TestRunningSession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	ctx := t.Context()
	r := New(rd.Client)
	const project, visitor, day = "p1", IDPrefix + "abc", Day("20260720")
	at := func(minute int) time.Time {
		return time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC).Add(time.Duration(minute) * time.Minute)
	}
	check := func(what, project, visitor string, minute int, want string) {
		t.Helper()
		got, reason := r.RunningSession(ctx, project, visitor, at(minute))
		if got != want || reason != DegradeNone {
			t.Errorf("%s: session %q (degraded: %q), want %q", what, got, reason, want)
		}
	}

	check("before any visit", project, visitor, 0, "")
	if keys, err := rd.Client.Keys(ctx, "*").Result(); err != nil || len(keys) != 0 {
		t.Errorf("asking left %q in Redis (%v), want nothing", keys, err)
	}

	visit, _ := r.SessionID(ctx, project, visitor, day, at(0))
	check("during a visit", project, visitor, 10, visit)
	check("just before it, in a batch that comes late", project, visitor, -5, visit)
	check("half an hour after its last event", project, visitor, 30, visit)
	check("later than that", project, visitor, 31, "")
	check("somebody else", project, IDPrefix+"other", 10, "")
	check("another project", "p2", visitor, 10, "")
	if next, _ := r.SessionID(ctx, project, visitor, day, at(31)); next == visit {
		t.Error("asking about the 30th minute made the visit longer")
	}
}

// Without an answer from Redis there is no visit to name. The caller learns why, as for an active event.
func TestRunningSession_Degraded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	rd := testutil.SetupRedis(t)
	r := New(rd.Client)
	const visitor = IDPrefix + "abc"
	at := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)

	key := sessKeyPrefix + "p1:" + visitor
	if err := rd.Client.Set(t.Context(), key, "not-a-session", sessionTTL).Err(); err != nil {
		t.Fatal(err)
	}
	if got, reason := r.RunningSession(t.Context(), "p1", visitor, at); got != "" || reason != DegradeCorruptState {
		t.Errorf("a value that is no session: got %q (degraded: %q), want none and %q", got, reason, DegradeCorruptState)
	}

	gone := redis.NewClient(rd.Client.Options()) // a client of its own, since the test's empties the database afterwards
	if err := gone.Close(); err != nil {
		t.Fatal(err)
	}
	if got, reason := New(gone).RunningSession(t.Context(), "p1", visitor, at); got != "" || reason != DegradeGetFailed {
		t.Errorf("without Redis: got %q (degraded: %q), want none and %q", got, reason, DegradeGetFailed)
	}
}
