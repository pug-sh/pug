package rollup30m

import (
	"context"
	"database/sql"
	"testing"
)

// SetAfterStep makes Rebuild call f after each of its steps, 1 to 7, and stop
// there with f's error, until the test ends.
func SetAfterStep(t testing.TB, f func(step int) error) {
	t.Helper()
	old := afterStep
	afterStep = f
	t.Cleanup(func() { afterStep = old })
}

// SetSpace makes Rebuild's first step read free bytes free on the disks and a
// table of size bytes, until the test ends.
func SetSpace(t testing.TB, free, size uint64) {
	t.Helper()
	old := readSpace
	readSpace = func(context.Context, *sql.DB, string) (uint64, uint64, error) { return free, size, nil }
	t.Cleanup(func() { readSpace = old })
}

// ViewQuery returns the view query a build creates the view with, where between
// the SELECT and the GROUP BY.
func (r *Rollup) ViewQuery(where string) string { return r.viewQuery(where) }
