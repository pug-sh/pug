package demo

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	seed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// TestDecideSeedAction pins the backfill gate's boundary: a completed backfill
// (n >= SeedCount) skips, an interrupted one (0 < n < SeedCount) warns rather
// than re-running into duplicates, and an empty project backfills.
func TestDecideSeedAction(t *testing.T) {
	const seedCount = 500_000
	tests := []struct {
		name string
		n    uint64
		want seedAction
	}{
		{"empty project", 0, seedBackfill},
		{"one event (interrupted)", 1, seedWarnPartial},
		{"just below target", seedCount - 1, seedWarnPartial},
		{"exactly target", seedCount, seedSkip},
		{"above target (live traffic grew it)", seedCount + 1000, seedSkip},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decideSeedAction(tt.n, seedCount); got != tt.want {
				t.Errorf("decideSeedAction(%d, %d) = %d, want %d", tt.n, seedCount, got, tt.want)
			}
		})
	}
}

// TestDecideProfileHeal pins the restart-reconciliation boundary: an empty
// Postgres side has nothing to copy from (warn), a ClickHouse count behind
// Postgres means a copy didn't finish (re-copy), and ClickHouse in sync or
// ahead (live signups are ClickHouse-only) is healthy (skip).
func TestDecideProfileHeal(t *testing.T) {
	tests := []struct {
		name string
		ch   uint64
		pg   int64
		want profileHealAction
	}{
		{"postgres empty", 0, 0, profileHealNoSource},
		{"postgres empty but clickhouse has live rows", 5, 0, profileHealNoSource},
		{"clickhouse behind (partial copy)", 1000, 6000, profileHealRecopy},
		{"clickhouse empty, postgres seeded", 0, 6000, profileHealRecopy},
		{"in sync", 6000, 6000, profileHealOK},
		{"clickhouse ahead (live signups)", 6100, 6000, profileHealOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decideProfileHeal(tt.ch, tt.pg); got != tt.want {
				t.Errorf("decideProfileHeal(%d, %d) = %d, want %d", tt.ch, tt.pg, got, tt.want)
			}
		})
	}
}

// TestEnabled pins the boolean parsing of PUG_DEMO_ENABLED, which gates whether
// `pug dev` auto-starts the demo worker. Only Go bool literals enable it; a
// human-friendly "yes"/"on" stays disabled but is flagged malformed so the
// misconfiguration is surfaced (warned) rather than silently swallowed.
func TestEnabled(t *testing.T) {
	tests := []struct {
		val           string
		want          bool
		wantMalformed bool
	}{
		{"true", true, false},
		{"1", true, false},
		{"t", true, false},
		{"TRUE", true, false},
		{"false", false, false},
		{"0", false, false},
		{"", false, false},
		{"yes", false, true},
		{"on", false, true},
		{"ture", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.val, func(t *testing.T) {
			t.Setenv("PUG_DEMO_ENABLED", tt.val)
			if got := Enabled(context.Background()); got != tt.want {
				t.Errorf("Enabled() with PUG_DEMO_ENABLED=%q = %v, want %v", tt.val, got, tt.want)
			}
			if _, malformed := parseEnabled(tt.val); malformed != tt.wantMalformed {
				t.Errorf("parseEnabled(%q) malformed = %v, want %v", tt.val, malformed, tt.wantMalformed)
			}
		})
	}
}

// unreadable is a ClickHouse connection whose queries fail.
type unreadable struct {
	driver.Conn
	err error
}

func (c unreadable) Query(context.Context, string, ...any) (driver.Rows, error) { return nil, c.err }

// The worker carries on from the stored events, so it must not start without them.
func TestStartWorkerReadsUsersBack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	want := errors.New("boom")
	if err := StartWorker(ctx, nil, unreadable{err: want}, Config{PeakSessionsPerMin: 1}, dbread.Project{ID: "proj"}); !errors.Is(err, want) {
		t.Errorf("StartWorker() = %v, want %v", err, want)
	}
}

// The worker writes the notes itself.
func TestStartWorkerWritesNotes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch, pg := testutil.SetupClickHouse(t), testutil.SetupPostgres(t)
	project, _, err := pgseed.SeedAccount(t.Context(), pg.PgW, false)
	if err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	// Something in the script can begin while the test runs.
	scripted := func() int { return len(seed.Notes(project.CreateTime.Time, time.Now())) }
	least, got := scripted(), 0
	var worker sync.WaitGroup
	worker.Go(func() {
		if err := StartWorker(ctx, pg.PgW, ch.Conn, Config{PeakSessionsPerMin: 1}, project); err != nil {
			t.Error(err)
		}
	})
	for start := time.Now(); got < least && time.Since(start) < 30*time.Second; time.Sleep(20 * time.Millisecond) {
		if err := pg.PgW.QueryRow(ctx, "select count(*) from annotations where project_id = $1", project.ID).Scan(&got); err != nil {
			t.Error(err)
			break
		}
	}
	stop()
	worker.Wait()
	if most := scripted(); least == 0 || got < least || got > most {
		t.Errorf("the worker wrote %d notes, want the script's %d to %d", got, least, most)
	}
}

// An old demo's worker ends soon after it lost the lock, since somebody else can have it by then. The next one goes on.
func TestOldDemoLosesItsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, ch, pg := t.Context(), testutil.SetupClickHouse(t).Conn, testutil.SetupPostgres(t).PgW
	project, _, err := pgseed.SeedAccount(ctx, pg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(ctx, "update projects set display_name = 'default' where id = $1", project.ID); err != nil {
		t.Fatal(err)
	}
	// Its visits from AI assistants and its crawler requests go back long enough, so there is nothing to fill in.
	longAgo := time.Now().AddDate(0, -8, 0)
	visit := seed.NewLiveGenerator().LiveBotSession(longAgo)[0]
	visit.AutoProperties["$channel"] = attribution.ChannelAIAssistants
	for _, e := range []seed.LiveEvent{visit, seed.LiveCrawlerRequest(project.ID, longAgo)} {
		if err := seed.InsertLiveEvent(ctx, ch, project.ID, e); err != nil {
			t.Fatal(err)
		}
	}

	count := func() (n uint64) {
		t.Helper()
		if err := ch.QueryRow(ctx, "SELECT count() FROM events").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// work starts the worker, and returns once it has written something.
	work := func(ctx context.Context) <-chan error {
		t.Helper()
		ended, before := make(chan error, 1), count()
		go func() { ended <- runOnce(ctx, Config{PeakSessionsPerMin: 1000, SeedCount: 1}, pg, ch) }()
		for began := time.Now(); count() == before; time.Sleep(20 * time.Millisecond) {
			if time.Since(began) > 30*time.Second {
				t.Fatal("the worker writes nothing")
			}
		}
		return ended
	}

	ended := work(ctx)
	if _, err := pg.Exec(ctx, `select pg_terminate_backend(l.pid, 10000) from pg_locks l join pg_database d on d.oid = l.database
		where l.locktype = 'advisory' and l.classid = $1 and d.datname = current_database()`, lockClass); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("without its lock the worker ended with %v, want the lock's error", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the worker goes on without its lock")
	}

	next, stop := context.WithCancel(ctx)
	defer stop()
	ended = work(next)
	stop()
	if err := <-ended; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("once it was stopped the next worker ended with %v", err)
	}
}

// The notes are written at the start and again within the hour when something in the script begins, which a sale does
// here at midnight. A write that fails is tried again an hour after it began, however long it took.
func TestNoteLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2026, 12, 29, 21, 30, 0, 0, time.UTC)))
		var writes []string
		w := &worker{writeNotes: func(_ context.Context, _ dbread.Project, now time.Time) error {
			writes = append(writes, now.UTC().Format(time.TimeOnly))
			time.Sleep(10 * time.Minute)
			if len(writes) == 1 {
				return errors.New("boom")
			}
			return nil
		}}
		ctx, cancel := context.WithCancel(t.Context())
		go w.noteLoop(ctx, dbread.Project{CreateTime: postgres.NewTimestamptz(time.Now())})
		time.Sleep(5 * time.Hour)
		cancel()
		synctest.Wait()
		if want := []string{"21:30:00", "22:30:00", "00:30:00"}; !slices.Equal(writes, want) {
			t.Errorf("notes written at %v, want %v", writes, want)
		}
	})
}

// newTestWorker builds a worker with the ensured-set initialized and a
// substitute profile inserter, the minimum ensureProfile needs without a
// ClickHouse connection.
func newTestWorker(insert func(context.Context, driver.Conn, string, seed.LiveProfile) error) *worker {
	return &worker{
		ensured:       make(map[string]struct{}),
		insertProfile: insert,
	}
}

// TestEnsureProfileDedupAndSkipsBots pins that a profile is created once per
// human user per run and never for a bot id (so bots stay profile-less).
func TestEnsureProfileDedupAndSkipsBots(t *testing.T) {
	var calls atomic.Int64
	w := newTestWorker(func(_ context.Context, _ driver.Conn, _ string, _ seed.LiveProfile) error {
		calls.Add(1)
		return nil
	})
	ctx := context.Background()

	w.ensureProfile(ctx, "user-00001")
	w.ensureProfile(ctx, "user-00001") // same user this run: deduped
	if got := calls.Load(); got != 1 {
		t.Fatalf("insert called %d times for one user, want 1", got)
	}

	w.ensureProfile(ctx, "bot-0001") // bots never get a profile
	if got := calls.Load(); got != 1 {
		t.Fatalf("insert called for a bot id (calls=%d)", got)
	}
}

// TestEnsureProfilePayload pins the LiveProfile the worker hands to the insert:
// the id is the session's distinct id, create_time is the user's join, and the
// properties + external id are exactly DemoProfileProperties(idx), the
// determinism the ReplacingMergeTree re-create relies on. A swapped or wrong-index
// field here would silently desync the live-created profile from its backfilled
// twin (flipping properties or create_time on the merge instead of being a no-op).
func TestEnsureProfilePayload(t *testing.T) {
	const distinctID = "user-00007"
	idx, ok := seed.HumanUserIndex(distinctID)
	if !ok {
		t.Fatalf("HumanUserIndex(%q) not ok", distinctID)
	}
	wantProps, wantExternalID := pgseed.DemoProfileProperties(idx)
	wantJoin := seed.DemoUserAt(idx).Join

	var got seed.LiveProfile
	w := newTestWorker(func(_ context.Context, _ driver.Conn, _ string, p seed.LiveProfile) error {
		got = p
		return nil
	})
	w.ensureProfile(context.Background(), distinctID)

	if got.ID != distinctID {
		t.Errorf("ID = %q, want %q", got.ID, distinctID)
	}
	if got.ExternalID != wantExternalID {
		t.Errorf("ExternalID = %q, want %q", got.ExternalID, wantExternalID)
	}
	if !got.CreateTime.Equal(wantJoin) {
		t.Errorf("CreateTime = %v, want %v (user join)", got.CreateTime, wantJoin)
	}
	if !reflect.DeepEqual(got.Properties, wantProps) {
		t.Errorf("Properties = %v, want %v", got.Properties, wantProps)
	}
}

// TestEnsureProfileRetriesOnFailure pins the best-effort retry: a failed insert
// unmarks the user so the next session re-attempts, and a later success marks it
// so it isn't created a third time.
func TestEnsureProfileRetriesOnFailure(t *testing.T) {
	var calls atomic.Int64
	w := newTestWorker(func(_ context.Context, _ driver.Conn, _ string, _ seed.LiveProfile) error {
		if calls.Add(1) == 1 {
			return errors.New("boom") // first attempt fails
		}
		return nil
	})
	ctx := context.Background()

	w.ensureProfile(ctx, "user-00002") // fails, so unmarked
	w.ensureProfile(ctx, "user-00002") // retried, succeeds and is marked
	w.ensureProfile(ctx, "user-00002") // already marked, so no further call
	if got := calls.Load(); got != 2 {
		t.Fatalf("insert called %d times, want 2 (one failure + one success)", got)
	}
}
