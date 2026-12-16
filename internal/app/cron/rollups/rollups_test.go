package rollups

import (
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/testutil"
)

// setupStack points Run at a fresh Postgres and ClickHouse.
func setupStack(t *testing.T) *testutil.TestPostgres {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	return pg
}

func TestRunWithNothingWaiting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := setupStack(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if at, ok := stamp(t, pg); ok {
		t.Errorf("stamped %s with nothing waiting", at)
	}
}

// An interval no longer than the tolerance would rebuild at every run, and a pass
// with no time can't rebuild at all. Run refuses both before it opens a pool:
// the URLs given here fail any pool opened.
func TestRunRefusesAnIntervalWithinTheTolerance(t *testing.T) {
	for _, c := range []struct{ name, value string }{
		{"PUG_ROLLUPS_INTERVAL", "1h"},
		{"PUG_ROLLUPS_INTERVAL", "0s"},
		{"PUG_ROLLUPS_PASS_TIMEOUT", "0s"},
	} {
		t.Run(c.name+"="+c.value, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "unparseable")
			t.Setenv("CLICKHOUSE_URL", "unparseable")
			t.Setenv(c.name, c.value)
			if err := Run(t.Context()); err == nil || !strings.Contains(err.Error(), c.name) {
				t.Errorf("Run: %v, want a refusal naming %s", err, c.name)
			}
		})
	}
}
