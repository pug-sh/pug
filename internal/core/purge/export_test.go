package purge

import "testing"

// SetAfterRead runs f after each of Check's reads of a table, with the table's
// name, until the test ends.
func SetAfterRead(t *testing.T, f func(table string)) {
	t.Helper()
	prev := afterRead
	afterRead = f
	t.Cleanup(func() { afterRead = prev })
}
