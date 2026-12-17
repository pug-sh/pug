package migrations

import (
	"context"
	"testing"
)

// SetCheckVersionForTest makes migration 023 use check in place of the version
// check until the test ends.
func SetCheckVersionForTest(t *testing.T, check func(context.Context, string) error) {
	t.Helper()
	prev := checkVersion
	checkVersion = check
	t.Cleanup(func() { checkVersion = prev })
}
