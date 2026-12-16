package rollup30m

import (
	"context"
	"strings"
	"testing"
	"time"
)

// SetAfterStep makes Rebuild call f after each of its steps, 1 to 7, and stop
// there with f's error, until the test ends.
func SetAfterStep(t testing.TB, f func(step int) error) {
	t.Helper()
	old := afterStep
	afterStep = f
	t.Cleanup(func() { afterStep = old })
}

// SetAfterTake makes a run call f once it has taken its lock, and stop there
// with f's error, until the test ends.
func SetAfterTake(t testing.TB, f func() error) {
	t.Helper()
	old := afterTake
	afterTake = f
	t.Cleanup(func() { afterTake = old })
}

// SetSpace makes Rebuild's first step read free bytes free on the disks, a
// table of size bytes and a copy of copySize bytes an earlier rebuild left,
// until the test ends.
func SetSpace(t testing.TB, free, size, copySize uint64) {
	t.Helper()
	old := readSpace
	readSpace = func(_ context.Context, _ querier, table string) (uint64, uint64, error) {
		if strings.HasSuffix(table, "_next") {
			return free, copySize, nil
		}
		return free, size, nil
	}
	t.Cleanup(func() { readSpace = old })
}

// SetEngine makes Rebuild's first step find engine as the database's, until the
// test ends.
func SetEngine(t testing.TB, engine string) {
	t.Helper()
	old := readEngine
	readEngine = func(context.Context, querier) (string, error) { return engine, nil }
	t.Cleanup(func() { readEngine = old })
}

// SetGrant makes Rebuild's first step find the user holding ALTER VIEW MODIFY
// QUERY on the rollup's view, or not, until the test ends.
func SetGrant(t testing.TB, held bool) {
	t.Helper()
	old := checkGrant
	checkGrant = func(context.Context, querier, string) (bool, error) { return held, nil }
	t.Cleanup(func() { checkGrant = old })
}

// Profile is what a run reads from its ClickHouse user's profile: a cap on
// max_execution_time, at TimeCap where Capped, whether the user can't change
// max_execution_time or timeout_overflow_mode, and the mode the latter reads.
type Profile struct {
	Capped                   bool
	TimeCap                  time.Duration
	TimeFixed, OverflowFixed bool
	Overflow                 string
}

// SetProfile makes a run read p as its ClickHouse user's profile, until the
// test ends.
func SetProfile(t testing.TB, p Profile) {
	t.Helper()
	old := readProfile
	readProfile = func(context.Context, querier) (profile, error) {
		return profile{capped: p.Capped, timeCap: p.TimeCap, timeFixed: p.TimeFixed, overflowFixed: p.OverflowFixed, overflow: p.Overflow}, nil
	}
	t.Cleanup(func() { readProfile = old })
}

// ReadProfile reads the profile of db's ClickHouse user as a run does.
func ReadProfile(ctx context.Context, db querier) (Profile, error) {
	p, err := userProfile(ctx, db)
	return Profile{Capped: p.capped, TimeCap: p.timeCap, TimeFixed: p.timeFixed, OverflowFixed: p.overflowFixed, Overflow: p.overflow}, err
}

// SetUnlockTimeout makes a run try to drop its lock for d, until the test ends.
func SetUnlockTimeout(t testing.TB, d time.Duration) {
	t.Helper()
	old := unlockTimeout
	unlockTimeout = d
	t.Cleanup(func() { unlockTimeout = old })
}

// ViewQuery returns the view query a build creates the view with, where between
// the SELECT and the GROUP BY.
func (r *Rollup) ViewQuery(where string) string { return r.viewQuery(where) }
