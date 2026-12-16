package rollups

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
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

// optsRecorder stands in for a rollup's Rebuild, recording the options each call
// was given.
type optsRecorder struct {
	table string
	seen  *[]rollup30m.Options
}

func (o optsRecorder) Rebuild(_ context.Context, _ *sql.DB, opts rollup30m.Options) error {
	*o.seen = append(*o.seen, opts)
	return nil
}

func (o optsRecorder) DropLeftCopy(context.Context, *sql.DB) error { return nil }

func (o optsRecorder) Table() string { return o.table }

func (o optsRecorder) CopyTable() string { return o.table + "_next" }

// An operator's caps reach each rebuild as given. Caps left unset reach it as 0,
// so Rebuild picks its defaults, which the ClickHouse user's profile can move, as
// rebuild-rollup does when no flag is given.
func TestPassHandsTheCapsToEachRebuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	const memoryVar, timeVar = "PUG_ROLLUPS_MAX_MEMORY_USAGE", "PUG_ROLLUPS_MAX_EXECUTION_TIME"
	for _, c := range []struct {
		name       string
		env        map[string]string
		wantMemory uint64
		wantTime   time.Duration
	}{
		{name: "set", env: map[string]string{memoryVar: "123456789", timeVar: "7m"}, wantMemory: 123456789, wantTime: 7 * time.Minute},
		{name: "unset"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{memoryVar, timeVar} {
				// t.Setenv restores k after the test; Unsetenv leaves it unset here.
				t.Setenv(k, "")
				if err := os.Unsetenv(k); err != nil {
					t.Fatal(err)
				}
			}
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			var cfg config
			if err := envconfig.Process(t.Context(), &cfg); err != nil {
				t.Fatalf("read the config: %v", err)
			}
			pg := testutil.SetupPostgres(t)
			seedWaiting(t, pg)
			var seen []rollup30m.Options
			p := newPass(pg.PgW, nil, cfg)
			p.rollups = []rebuilder{
				optsRecorder{table: "numeric", seen: &seen},
				optsRecorder{table: "events", seen: &seen},
			}
			if err := p.run(t.Context()); err != nil {
				t.Fatalf("run: %v", err)
			}
			if len(seen) != 2 {
				t.Fatalf("%d rebuilds, want 2", len(seen))
			}
			for i, o := range seen {
				if o.MaxMemoryUsage != c.wantMemory || o.MaxExecutionTime != c.wantTime {
					t.Errorf("rebuild %d got max memory %d and execution time %s, want %d and %s",
						i, o.MaxMemoryUsage, o.MaxExecutionTime, c.wantMemory, c.wantTime)
				}
			}
		})
	}
}
