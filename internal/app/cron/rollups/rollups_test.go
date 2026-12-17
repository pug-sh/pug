package rollups

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// setupStack points Run at a fresh Postgres and ClickHouse.
func setupStack(t *testing.T) (*testutil.TestPostgres, *testutil.TestClickHouse) {
	t.Helper()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	return pg, ch
}

func TestRunWithNothingWaiting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg, _ := setupStack(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if at, ok := stamp(t, pg); ok {
		t.Errorf("stamped %s with nothing waiting", at)
	}
}

// OpenDB skips the version check every server connection runs, so Run runs it
// before its pass touches a rollup. On a server the check refuses, a waiting
// request stays unmarked, nothing is stamped, and a copy a rebuild left stays.
func TestRunRefusesAServerBelowTheFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg, ch := setupStack(t)
	_, id := seedWaiting(t, pg)
	copyTable := rollup30m.Numeric.CopyTable()
	if err := ch.Conn.Exec(ctx, "CREATE TABLE "+copyTable+" AS "+rollup30m.Numeric.Table()); err != nil {
		t.Fatalf("leave a copy: %v", err)
	}
	refusal := errors.New("too old for this release of pug")
	var version string
	prev := checkVersion
	t.Cleanup(func() { checkVersion = prev })
	checkVersion = func(_ context.Context, v string) error {
		version = v
		return refusal
	}

	if err := Run(ctx); !errors.Is(err, refusal) {
		t.Errorf("Run: %v, want the version check's refusal", err)
	}
	if version == "" {
		t.Error("the check got no version, want the server's")
	}
	if cleared(t, pg, id) {
		t.Error("marked the waiting request on a refused server")
	}
	if at, ok := stamp(t, pg); ok {
		t.Errorf("stamped %s on a refused server", at)
	}
	var n uint64
	if err := ch.Conn.QueryRow(ctx,
		"SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = ?", copyTable).Scan(&n); err != nil {
		t.Fatalf("look for the copy: %v", err)
	}
	if n != 1 {
		t.Errorf("dropped %s on a refused server", copyTable)
	}
}

// clickhouse-go sends a context's deadline as max_execution_time, which a
// profile that fixes the setting refuses. The version read sends none, so such
// a profile doesn't fail every run before it starts.
func TestRunReadsTheVersionWithoutThePassDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	_, ch := setupStack(t)
	const comment = "rollups-version-read"
	u, err := url.Parse(ch.URL)
	if err != nil {
		t.Fatalf("parse the ClickHouse URL: %v", err)
	}
	q := u.Query()
	q.Set("log_comment", comment)
	u.RawQuery = q.Encode()
	t.Setenv("CLICKHOUSE_URL", u.String())

	if err := Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := ch.Conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush the logs: %v", err)
	}
	var sent []string
	if err := ch.Conn.QueryRow(ctx, "SELECT groupArray(Settings['max_execution_time']) FROM system.query_log "+
		"WHERE current_database = currentDatabase() AND log_comment = ? AND type = 'QueryStart' AND query = 'SELECT version()'",
		comment).Scan(&sent); err != nil {
		t.Fatalf("read what the version read sent: %v", err)
	}
	if len(sent) != 1 || sent[0] != "" {
		t.Errorf("the version reads sent max_execution_time %q, want one read that sent none", sent)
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
