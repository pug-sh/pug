package rollup30m

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// SetAfterStep makes Rebuild call f after each of its steps, 1 to 9, and stop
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
// max_execution_time, at TimeCap where Capped, a minimum, at TimeMin where
// Floored, whether the user can't change max_execution_time, at TimeFixedAt,
// the values of max_execution_time it refuses, the value of each other
// setting the run sends that the user can't change, and the limits on each the
// user can change within them.
type Profile struct {
	Capped         bool
	TimeCap        time.Duration
	Floored        bool
	TimeMin        time.Duration
	TimeFixed      bool
	TimeFixedAt    time.Duration
	TimeDisallowed []time.Duration
	Fixed          map[string]string
	Bounds         map[string]Bound
}

// Bound is what a profile says of a setting the user can change within limits:
// its value, its minimum and maximum, empty where it sets none, and the values
// it refuses.
type Bound struct {
	Value, Min, Max string
	Disallowed      []string
}

// ProfileSettings are the settings a run sends whose limits in the user's
// profile it reads.
var ProfileSettings = profileSettings

// SetProfile makes a run read p as its ClickHouse user's profile, until the
// test ends.
func SetProfile(t testing.TB, p Profile) {
	t.Helper()
	var limits map[string]limit
	add := func(name string, l limit) {
		if limits == nil {
			limits = map[string]limit{}
		}
		limits[name] = l
	}
	for name, v := range p.Fixed {
		add(name, limit{value: v, fixed: true})
	}
	for name, b := range p.Bounds {
		add(name, limit{value: b.Value, min: b.Min, max: b.Max, disallowed: b.Disallowed})
	}
	old := readProfile
	readProfile = func(context.Context, querier) (profile, error) {
		return profile{
			capped: p.Capped, timeCap: p.TimeCap, floored: p.Floored, timeMin: p.TimeMin,
			timeFixed: p.TimeFixed, timeFixedAt: p.TimeFixedAt, timeDisallowed: p.TimeDisallowed, limits: limits,
		}, nil
	}
	t.Cleanup(func() { readProfile = old })
}

// ReadProfile reads the profile of db's ClickHouse user as a run does.
func ReadProfile(ctx context.Context, db querier) (Profile, error) {
	p, err := userProfile(ctx, db)
	out := Profile{
		Capped: p.capped, TimeCap: p.timeCap, Floored: p.floored, TimeMin: p.timeMin,
		TimeFixed: p.timeFixed, TimeFixedAt: p.timeFixedAt, TimeDisallowed: p.timeDisallowed,
	}
	for name, l := range p.limits {
		if l.fixed {
			if out.Fixed == nil {
				out.Fixed = map[string]string{}
			}
			out.Fixed[name] = l.value
			continue
		}
		if out.Bounds == nil {
			out.Bounds = map[string]Bound{}
		}
		out.Bounds[name] = Bound{Value: l.value, Min: l.min, Max: l.max, Disallowed: l.disallowed}
	}
	return out, err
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

// Risen returns, for each project whose rows a delete removed from the live
// table between the floors before and after, the bucket a rebuild deletes its
// rows below, given limit, the cutover's bucket.
func Risen(before, after map[string]time.Time, limit time.Time) map[string]time.Time {
	return risen(before, after, limit)
}

// EventsRange returns the range of occur_time a rebuild reads events over for
// ids, given their lowest buckets in the table it deletes from and their
// bounds.
func EventsRange(lowest, bounds map[string]time.Time, ids []string) (from, to time.Time) {
	return eventsRange(lowest, bounds, ids)
}

// KeepEvents returns bounds, each lowered to the start of the UTC month of the
// project's first row in events, from first, where that row is below it.
func KeepEvents(bounds, first map[string]time.Time) map[string]time.Time {
	return keepEvents(bounds, first)
}

// EventsFloors reads each of projects' first occur_time in events in [from,
// to), with the deletes still running on events applied.
func EventsFloors(ctx context.Context, db *sql.DB, projects []string, from, to time.Time) (map[string]time.Time, error) {
	return eventsFloors(ctx, db, projects, from, to)
}

// EventsFloorsStmt returns the read EventsFloors sends, and its arguments.
func EventsFloorsStmt(projects []string, from, to time.Time) (string, []any) {
	s := eventsFloorsStmt(projects, from, to)
	return s.query, s.args
}

// DeleteStatements returns the statements that delete each project's rows of
// table below its bound, chunk projects at most to one, each as its query and
// its arguments.
func DeleteStatements(table string, bounds map[string]time.Time, chunk int) []string {
	var out []string
	for _, s := range deleteStatements(table, bounds, chunk) {
		out = append(out, s.query+" "+fmt.Sprint(s.args))
	}
	return out
}

// SetDeleteWait makes each of a rebuild's waits on a table's mutations give up
// after d, until the test ends.
func SetDeleteWait(t testing.TB, d time.Duration) {
	t.Helper()
	old := deleteWait
	deleteWait = d
	t.Cleanup(func() { deleteWait = old })
}

// WithoutDeadline returns ctx as a run hands it to its statements.
func WithoutDeadline(ctx context.Context) context.Context { return withoutDeadline(ctx) }

// Flag is r's --rollup value on pug clickhouse rebuild-rollup.
func (r *Rollup) Flag() string { return r.flag }
