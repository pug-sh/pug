package rollups

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// standIn stands in for a rollup. Its Rebuild records its table in calls, runs
// during, and returns err. Its DropLeftCopy records "drop" and its table in
// drops, where set, and returns dropErr.
type standIn struct {
	table   string
	err     error
	calls   *[]string
	during  func()
	drops   *[]string
	dropErr error
}

func (s standIn) Rebuild(context.Context, *sql.DB, rollup30m.Options) error {
	*s.calls = append(*s.calls, s.table)
	if s.during != nil {
		s.during()
	}
	return s.err
}

func (s standIn) DropLeftCopy(context.Context, *sql.DB) error {
	if s.drops != nil {
		*s.drops = append(*s.drops, "drop "+s.table)
	}
	return s.dropErr
}

func (s standIn) Table() string { return s.table }

func (s standIn) CopyTable() string { return s.table + "_next" }

// newStandIns returns stand-ins for the numeric and event rollups, which the
// job rebuilds in that order, recording their calls in calls.
func newStandIns(calls *[]string) (numeric, events standIn) {
	return standIn{table: "numeric", calls: calls}, standIn{table: "events", calls: calls}
}

// standInPass builds Run's pass over pg, with the default interval and the given
// rollups.
func standInPass(pg *testutil.TestPostgres, rollups ...rebuilder) *pass {
	p := newPass(pg.PgW, nil, config{Interval: 720 * time.Hour})
	p.rollups = rollups
	return p
}

// seedWaiting records an erase request that completed an hour ago having found
// events, in a new project.
func seedWaiting(t *testing.T, pg *testutil.TestPostgres) (projectID, id string) {
	t.Helper()
	return seedRequest(t, pg, "erase", "completed", 3, time.Now().Add(-time.Hour))
}

// stamp reads the listing time a pass stamped as its last rebuild's, if any.
func stamp(t *testing.T, pg *testutil.TestPostgres) (time.Time, bool) {
	t.Helper()
	var at time.Time
	err := pg.PgW.QueryRow(t.Context(), "select last_run_at from cron_state where task = 'rollups.rebuild'").Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false
	}
	if err != nil {
		t.Fatalf("read the stamp: %v", err)
	}
	return at, true
}

// clearedAt reads request id's rollups_cleared_at, zero while it is null.
func clearedAt(t *testing.T, pg *testutil.TestPostgres, id string) time.Time {
	t.Helper()
	var at *time.Time
	if err := pg.PgW.QueryRow(t.Context(),
		"select rollups_cleared_at from compliance_requests where id = $1", id).Scan(&at); err != nil {
		t.Fatalf("read request %s: %v", id, err)
	}
	if at == nil {
		return time.Time{}
	}
	return *at
}

func TestPassWithNothingWaiting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	done := time.Now().Add(-time.Hour)
	seedRequest(t, pg, "export", "completed", 3, done)
	seedRequest(t, pg, "erase", "failed", 3, time.Time{})
	_, marked := seedRequest(t, pg, "erase", "completed", 3, done)
	exec(t, pg, "update compliance_requests set rollups_cleared_at = now() where id = $1", marked)

	var calls []string
	numeric, events := newStandIns(&calls)
	if err := standInPass(pg, numeric, events).run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("rebuilt %v with nothing waiting", calls)
	}
	if at, ok := stamp(t, pg); ok {
		t.Errorf("stamped %s with nothing waiting", at)
	}
}

// Every run drops the copies a rebuild left, before any rebuild, whether a
// request waits or not: the old table a swap left holds the values the rebuild
// cleared, and a purge waits on it.
func TestPassDropsLeftCopiesFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, c := range []struct {
		name    string
		waiting bool
		want    []string
	}{
		{"nothing waiting", false, []string{"drop numeric", "drop events"}},
		{"a request waiting", true, []string{"drop numeric", "drop events", "numeric", "events"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pg := testutil.SetupPostgres(t)
			if c.waiting {
				seedWaiting(t, pg)
			}
			var calls []string
			numeric, events := newStandIns(&calls)
			numeric.drops, events.drops = &calls, &calls
			if err := standInPass(pg, numeric, events).run(t.Context()); err != nil {
				t.Fatalf("run: %v", err)
			}
			if !slices.Equal(calls, c.want) {
				t.Errorf("calls %v, want %v", calls, c.want)
			}
		})
	}
}

// A copy that doesn't drop fails every run until it goes, though nothing
// waits, and the other rollup's copy still goes. A copy whose lock another
// build holds stays without failing the run: it may be that build's.
func TestPassFailsWhileALeftCopyWontDrop(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, c := range []struct {
		name    string
		dropErr error
		fails   bool
	}{
		{"the drop fails", errors.New("drop failed"), true},
		{"another build holds the lock", fmt.Errorf("numeric: %w", rollup30m.ErrBuildRunning), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pg := testutil.SetupPostgres(t)
			var calls []string
			numeric, events := newStandIns(&calls)
			numeric.drops, events.drops = &calls, &calls
			numeric.dropErr = c.dropErr
			err := standInPass(pg, numeric, events).run(t.Context())
			if c.fails && !errors.Is(err, c.dropErr) {
				t.Errorf("run = %v, want the drop's error", err)
			}
			if !c.fails && err != nil {
				t.Errorf("run = %v, want nil", err)
			}
			if want := []string{"drop numeric", "drop events"}; !slices.Equal(calls, want) {
				t.Errorf("calls %v, want %v", calls, want)
			}
		})
	}
}

func TestPassRebuildsAndMarks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	_, id := seedWaiting(t, pg)
	var calls []string
	numeric, events := newStandIns(&calls)

	before := pgNow(t, pg)
	err := standInPass(pg, numeric, events).run(t.Context())
	after := pgNow(t, pg)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := []string{"numeric", "events"}; !slices.Equal(calls, want) {
		t.Errorf("rebuilt %v, want %v", calls, want)
	}
	marked := clearedAt(t, pg, id)
	if marked.IsZero() {
		t.Fatal("the waiting request was not marked")
	}
	at, ok := stamp(t, pg)
	if !ok {
		t.Fatal("no stamp")
	}
	if at.Before(before) || at.After(after) {
		t.Errorf("stamped %s, want the listing time, between %s and %s", at, before, after)
	}
	if at.After(marked) {
		t.Errorf("stamped %s, after the mark at %s", at, marked)
	}
}

func TestPassWaitsOutTheInterval(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	_, id := seedWaiting(t, pg)
	var calls []string
	numeric, events := newStandIns(&calls)
	p := standInPass(pg, numeric, events)
	if err := p.state.MarkRun(t.Context(), taskRebuild, time.Now().Add(-10*24*time.Hour)); err != nil {
		t.Fatalf("MarkRun: %v", err)
	}

	if err := p.run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("rebuilt %v 10 days after the last rebuild", calls)
	}
	if cleared(t, pg, id) {
		t.Error("marked a request no rebuild cleared")
	}
}

// A request that completes while the rebuilds run isn't marked, even one whose
// completed_at, its transaction's start, is before the listing: the rebuilds may
// have read its events before its deletes were done.
func TestPassLeavesARequestCompletedAfterTheListing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	_, first := seedWaiting(t, pg)
	var second string
	var calls []string
	numeric, events := newStandIns(&calls)
	numeric.during = func() { _, second = seedWaiting(t, pg) }
	p := standInPass(pg, numeric, events)

	if err := p.run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !cleared(t, pg, first) {
		t.Error("the listed request was not marked")
	}
	if cleared(t, pg, second) {
		t.Error("marked a request that completed after the listing")
	}

	calls = nil
	if err := p.run(t.Context()); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("rebuilt %v again inside the interval", calls)
	}
	if cleared(t, pg, second) {
		t.Error("marked a request no rebuild cleared")
	}
}

func TestPassOutcomes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	swapped := fmt.Errorf("numeric: %w: boom", rollup30m.ErrSwapped)
	reset := errors.New("connection reset")
	for _, c := range []struct {
		name                  string
		numericErr, eventsErr error
		cancelIn              string // the stand-in whose call cancels the pass's context
		wantCalls             []string
		wantMarked            bool  // and stamped; neither when false
		wantErr               error // nil when the pass returns nil
	}{
		{
			name:       "numeric swapped, then stopped",
			numericErr: swapped,
			wantCalls:  []string{"numeric", "events"}, wantMarked: true, wantErr: rollup30m.ErrSwapped,
		},
		{
			name:       "numeric swapped, then the pass was cut off",
			numericErr: swapped, cancelIn: "numeric",
			wantCalls: []string{"numeric"}, wantErr: rollup30m.ErrSwapped,
		},
		{
			name:      "events swapped, then the pass was cut off",
			eventsErr: swapped, cancelIn: "events",
			wantCalls: []string{"numeric", "events"}, wantMarked: true, wantErr: rollup30m.ErrSwapped,
		},
		{
			name:      "another build of events running",
			eventsErr: rollup30m.ErrBuildRunning,
			wantCalls: []string{"numeric", "events"},
		},
		{
			name:       "numeric refused",
			numericErr: rollup30m.ErrNotBuilt,
			wantCalls:  []string{"numeric"}, wantErr: rollup30m.ErrNotBuilt,
		},
		{
			name:       "numeric cut off",
			numericErr: context.Canceled, cancelIn: "numeric",
			wantCalls: []string{"numeric"}, wantErr: context.Canceled,
		},
		{
			name:      "events failed",
			eventsErr: reset,
			wantCalls: []string{"numeric", "events"}, wantErr: reset,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pg := testutil.SetupPostgres(t)
			_, id := seedWaiting(t, pg)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			numeric, events := newStandIns(&calls)
			numeric.err, events.err = c.numericErr, c.eventsErr
			switch c.cancelIn {
			case "numeric":
				numeric.during = cancel
			case "events":
				events.during = cancel
			}

			err := standInPass(pg, numeric, events).run(ctx)
			if c.wantErr == nil && err != nil {
				t.Errorf("run: %v, want nil", err)
			}
			if c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Errorf("run: %v, want %v", err, c.wantErr)
			}
			if !slices.Equal(calls, c.wantCalls) {
				t.Errorf("rebuilt %v, want %v", calls, c.wantCalls)
			}
			if got := cleared(t, pg, id); got != c.wantMarked {
				t.Errorf("marked = %v, want %v", got, c.wantMarked)
			}
			if _, got := stamp(t, pg); got != c.wantMarked {
				t.Errorf("stamped = %v, want %v", got, c.wantMarked)
			}
		})
	}
}

func TestPassFailsWhileARequestIsOverdue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	completed := time.Now().Add(-33 * 24 * time.Hour)
	t.Run("the last rebuild a day ago", func(t *testing.T) {
		pg := testutil.SetupPostgres(t)
		seedRequest(t, pg, "erase", "completed", 3, completed)
		var calls []string
		numeric, events := newStandIns(&calls)
		p := standInPass(pg, numeric, events)
		if err := p.state.MarkRun(t.Context(), taskRebuild, time.Now().Add(-24*time.Hour)); err != nil {
			t.Fatalf("MarkRun: %v", err)
		}
		if err := p.run(t.Context()); !errors.Is(err, errOverdue) {
			t.Errorf("run: %v, want errOverdue", err)
		}
		if len(calls) != 0 {
			t.Errorf("rebuilt %v a day after the last rebuild", calls)
		}
	})
	t.Run("another build running", func(t *testing.T) {
		pg := testutil.SetupPostgres(t)
		_, id := seedRequest(t, pg, "erase", "completed", 3, completed)
		var calls []string
		numeric, events := newStandIns(&calls)
		events.err = rollup30m.ErrBuildRunning
		if err := standInPass(pg, numeric, events).run(t.Context()); !errors.Is(err, errOverdue) {
			t.Errorf("run: %v, want errOverdue", err)
		}
		if cleared(t, pg, id) {
			t.Error("marked a request no rebuild cleared")
		}
	})
}

// Purging a listed request's project mid-pass deletes the request, so marking
// finds fewer rows than it was given, which is no failure.
func TestPassMarksWhenAListedProjectWasPurged(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	purged, _ := seedWaiting(t, pg)
	_, kept := seedWaiting(t, pg)
	var calls []string
	numeric, events := newStandIns(&calls)
	numeric.during = func() { exec(t, pg, "delete from projects where id = $1", purged) }

	if err := standInPass(pg, numeric, events).run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !cleared(t, pg, kept) {
		t.Error("the request left in place was not marked")
	}
	if _, ok := stamp(t, pg); !ok {
		t.Error("no stamp")
	}
}

// The stamp outlives the marks it went with: purging their project deletes them,
// and the job still waits out the interval.
func TestPassKeepsItsCadenceWhenAProjectIsPurged(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	purged, _ := seedWaiting(t, pg)
	var calls []string
	numeric, events := newStandIns(&calls)
	p := standInPass(pg, numeric, events)
	if err := p.run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	exec(t, pg, "delete from projects where id = $1", purged)
	seedWaiting(t, pg)

	calls = nil
	if err := p.run(t.Context()); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("rebuilt %v again inside the interval", calls)
	}
}

// A run whose marking fails stamps nothing, so the next run rebuilds and marks.
func TestPassRetriesAfterAFailedMarking(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	_, id := seedWaiting(t, pg)
	var calls []string
	numeric, events := newStandIns(&calls)
	numeric.during = func() {
		exec(t, pg, "alter table compliance_requests add constraint no_marks check (rollups_cleared_at is null) not valid")
	}

	err := standInPass(pg, numeric, events).run(t.Context())
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("run: %v, want the marking's check violation (23514)", err)
	}
	if cleared(t, pg, id) {
		t.Error("marked through a check that refuses every mark")
	}
	if at, ok := stamp(t, pg); ok {
		t.Errorf("stamped %s although the marking failed", at)
	}

	exec(t, pg, "alter table compliance_requests drop constraint no_marks")
	calls = nil
	numeric.during = nil
	if err := standInPass(pg, numeric, events).run(t.Context()); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if want := []string{"numeric", "events"}; !slices.Equal(calls, want) {
		t.Errorf("rebuilt %v, want %v", calls, want)
	}
	if !cleared(t, pg, id) {
		t.Error("the second run did not mark the request")
	}
}
