package rollup30m_test

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// faulty is ClickHouse's database/sql driver with a fault on some statements:
// for each one, fault says whether it runs and the error its connection answers
// with. clickhouse-go answers driver.ErrBadConn when the connection breaks,
// before the statement goes out or after, once the server may have run it.
type faulty struct {
	inner sqldriver.Connector
	fault func(query string) (run bool, err error)
}

func (f *faulty) Connect(ctx context.Context) (sqldriver.Conn, error) {
	c, err := f.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return faultyConn{Conn: c, f: f}, nil
}

func (f *faulty) Driver() sqldriver.Driver { return f.inner.Driver() }

// faultyConn passes everything database/sql asks of a connection to
// clickhouse-go's, after the fault.
type faultyConn struct {
	sqldriver.Conn
	f *faulty
}

func (c faultyConn) ExecContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Result, error) {
	run, fault := c.f.fault(query)
	if !run {
		return nil, fault
	}
	res, err := c.Conn.(sqldriver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil && fault != nil {
		return nil, fault
	}
	return res, err
}

func (c faultyConn) QueryContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
	if run, fault := c.f.fault(query); !run {
		return nil, fault
	}
	return c.Conn.(sqldriver.QueryerContext).QueryContext(ctx, query, args)
}

func (c faultyConn) CheckNamedValue(nv *sqldriver.NamedValue) error {
	return c.Conn.(sqldriver.NamedValueChecker).CheckNamedValue(nv)
}

func (c faultyConn) ResetSession(ctx context.Context) error {
	return c.Conn.(sqldriver.SessionResetter).ResetSession(ctx)
}

// openFaulty opens the test's database through faulty with fault.
func openFaulty(t *testing.T, ch *testutil.TestClickHouse, fault func(query string) (bool, error)) *sql.DB {
	t.Helper()
	opts, err := clickhouse.ParseDSN(ch.URL)
	if err != nil {
		t.Fatalf("parse %s: %v", ch.URL, err)
	}
	db := sql.OpenDB(&faulty{inner: clickhouse.Connector(opts), fault: fault})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// breakOnce is a fault that breaks the connection of the nth statement that
// holds sub: after it runs when ran is set, as a reply lost on its way back,
// or before. It keeps every statement that follows the break, on any
// connection, for after.
type breakOnce struct {
	sub string
	nth int
	ran bool

	mu    sync.Mutex
	seen  int
	after []string
}

func (b *breakOnce) fault(query string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen >= b.nth {
		b.after = append(b.after, query)
		return true, nil
	}
	if strings.Contains(query, b.sub) {
		if b.seen++; b.seen == b.nth {
			return b.ran, sqldriver.ErrBadConn
		}
	}
	return true, nil
}

// TestIntegration_ARunStopsWhereItsConnectionBreaks breaks a run's connection at
// a statement, as a restart of ClickHouse or the network does, once after the
// statement ran and once before. database/sql retries a statement whose
// connection answers driver.ErrBadConn on another connection, and clickhouse-go
// answers that when the reply is lost too: a month inserted twice, or an
// EXCHANGE TABLES that swaps the old table back. A run stops at the break
// instead, with only its lock's release after it, and for a rebuild the drops
// of its copy and the copy's view, and a rerun finishes.
func TestIntegration_ARunStopsWhereItsConnectionBreaks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	build := func(ctx context.Context, r *rollup30m.Rollup, db *sql.DB) error {
		return r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
	}
	rebuild := func(ctx context.Context, r *rollup30m.Rollup, db *sql.DB) error {
		return r.Rebuild(ctx, db, noWait)
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			for _, c := range []struct {
				name string
				at   *breakOnce
				run  func(context.Context, *rollup30m.Rollup, *sql.DB) error
				// live is the table readers get once the run stopped: the
				// rebuilt one once the exchange ran.
				live bool
			}{
				{"reply lost on the lock", &breakOnce{sub: "CREATE TABLE " + r.Table() + "_build_lock", nth: 1, ran: true}, rebuild, false},
				{"reply lost on a month of the build", &breakOnce{sub: "INSERT INTO " + r.Table() + " (", nth: 1, ran: true}, build, false},
				{"reply lost on a month of the copy", &breakOnce{sub: "INSERT INTO " + r.Table() + "_next (", nth: 1, ran: true}, rebuild, false},
				{"reply lost on the exchange", &breakOnce{sub: "EXCHANGE TABLES", nth: 1, ran: true}, rebuild, true},
				{"broken before the clock read after the copy's view", &breakOnce{sub: "now64(3)", nth: 2}, rebuild, false},
			} {
				t.Run(c.name, func(t *testing.T) {
					ch := testutil.SetupClickHouse(t)
					ctx := context.Background()
					db := open(t, ch)
					seedMonths(ctx, t, ch.Conn)
					if err := build(ctx, r, db); err != nil {
						t.Fatalf("Build: %v", err)
					}
					writeStaleRow(ctx, t, db, r)

					err := c.run(ctx, r, openFaulty(t, ch, c.at.fault))
					if !errors.Is(err, sqldriver.ErrBadConn) {
						t.Fatalf("the run = %v, want it stopped by the broken connection", err)
					}
					// A copy drops with SYNC before the exchange, when no reader holds it.
					drops := []string{"DROP VIEW IF EXISTS " + r.Table() + "_next_mv",
						"DROP TABLE IF EXISTS " + r.Table() + "_next", "DROP TABLE IF EXISTS " + r.Table() + "_next SYNC"}
					for _, q := range c.at.after {
						if !strings.Contains(q, r.Table()+"_build_lock") && !slices.Contains(drops, q) {
							t.Errorf("the run went on after its connection broke: %s", q)
						}
					}
					if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", r.Table()+"_build_lock"); n != 0 {
						t.Errorf("the run left %d of a copy, the copy's view and its lock", n)
					}
					if c.live {
						matchesFreshBuild(ctx, t, db, r)
					}

					if err := c.run(ctx, r, db); err != nil {
						t.Fatalf("rerun: %v", err)
					}
					matchesFreshBuild(ctx, t, db, r)
					noLeftovers(ctx, t, db, r)
				})
			}
		})
	}
}

// TestIntegration_ARunThatKeepsItsLockSaysItFinished fails every drop of a
// finished build's lock. The build's error says it finished: its view serves,
// and only the lock stays, refusing later runs until dropped by hand.
func TestIntegration_ARunThatKeepsItsLockSaysItFinished(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		rollup30m.SetUnlockTimeout(t, time.Second)
		lock := r.Table() + "_build_lock"
		faulty := openFaulty(t, ch, func(query string) (bool, error) {
			if strings.Contains(query, "DROP TABLE IF EXISTS "+lock) {
				return false, errors.New("injected")
			}
			return true, nil
		})

		err := r.Build(ctx, faulty, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
		if err == nil || !strings.Contains(err.Error(), "the build finished") || !strings.Contains(err.Error(), "DROP TABLE "+lock) {
			t.Fatalf("Build = %v, want an error saying the build finished and naming DROP TABLE %s", err, lock)
		}
		mustBuilt(ctx, t, db, r, true)
	})
}

// TestIntegration_ALostReleaseKeepsTheNextRunsLock loses the reply to a finished
// build's drop of its lock, which ran, and another run then takes the lock, as
// one can once it is gone. The build reads the lock again before it drops
// anything more, and leaves that run's lock: database/sql would send the drop
// again on another connection, dropping the other run's lock.
func TestIntegration_ALostReleaseKeepsTheNextRunsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		lock := r.Table() + "_build_lock"
		var mu sync.Mutex
		lost, taken := false, false
		faulty := openFaulty(t, ch, func(query string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !lost && query == "DROP TABLE IF EXISTS "+lock:
				lost = true
				return true, sqldriver.ErrBadConn
			case lost && !taken:
				taken = true
				if err := takeLock(ctx, db, r, "other"); err != nil {
					t.Errorf("take the lock: %v", err)
				}
			}
			return true, nil
		})

		if err := r.Build(ctx, faulty, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		if !taken {
			t.Fatal("nothing followed the lost drop")
		}
		if n := tablesNamed(ctx, t, db, lock); n != 1 {
			t.Fatal("the build dropped the lock the other run took")
		}
		if n := count(ctx, t, db, "SELECT count() FROM "+lock+" WHERE run = 'other'"); n != 1 {
			t.Errorf("the lock holds %d rows of the run that took it, want 1", n)
		}
	})
}

// TestIntegration_ARunOverHTTPRefuses runs a build, a rebuild and a drop over
// ClickHouse's HTTP interface, where each statement is a request of its own, so
// a restart of ClickHouse between two goes unnoticed and a run could act after
// another run took its lock over. Each refuses before it takes the lock, and
// leaves the rollup's view the one it found. So it does over a URL whose
// session_id carries the run's tag from one request to the next, and for a user
// who may not read system.processes, to whom only the tag tells the protocol.
func TestIntegration_ARunOverHTTPRefuses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, tc := range []struct {
		name     string
		query    url.Values
		settings clickhouse.Settings
	}{
		{name: "plain"},
		{name: "named session", query: url.Values{"session_id": {"one"}}},
		{name: "no grant", settings: noProcessesGrant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				overHTTP := openURL(t, ch.HTTPURL, tc.query)
				viewID := func() string {
					t.Helper()
					var id string
					if err := db.QueryRowContext(ctx, "SELECT toString(uuid) FROM system.tables WHERE database = currentDatabase() AND name = ?",
						r.View()).Scan(&id); err != nil {
						t.Fatalf("read %s's uuid: %v", r.View(), err)
					}
					return id
				}
				before := viewID()

				runCtx := clickhouse.Context(ctx, clickhouse.WithSettings(tc.settings))
				for _, run := range []struct {
					name string
					run  func() error
				}{
					{"build", func() error {
						return r.Build(runCtx, overHTTP, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
					}},
					{"rebuild", func() error { return r.Rebuild(runCtx, overHTTP, noWait) }},
					{"drop", func() error { return r.Drop(runCtx, overHTTP) }},
				} {
					if err := run.run(); !errors.Is(err, rollup30m.ErrNotNative) {
						t.Errorf("%s over HTTP = %v, want ErrNotNative", run.name, err)
					}
				}
				if n := tablesNamed(ctx, t, db, r.Table()+"_build_lock"); n != 0 {
					t.Error("a run over HTTP left a lock")
				}
				if after := viewID(); after != before {
					t.Errorf("a run over HTTP replaced %s", r.View())
				}
			})
		})
	}
}

// TestIntegration_ARunLeavesNoTagInThePool runs a build on a pool of one
// connection, then reads log_comment through the pool. A run tags its
// connection's session with the run, and whatever takes a connection from the
// pool next, such as the rest of pug migrate, must not carry that tag.
func TestIntegration_ARunLeavesNoTagInThePool(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		db.SetMaxOpenConns(1)

		if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		var comment string
		if err := db.QueryRowContext(ctx, "SELECT getSetting('log_comment')").Scan(&comment); err != nil {
			t.Fatalf("read log_comment: %v", err)
		}
		if comment != "" {
			t.Errorf("the pool's connection carries log_comment %q after the build", comment)
		}
	})
}

// TestIntegration_ARunOverAURLSettingItsTagBuilds builds over the native
// protocol with log_comment set in the URL. clickhouse-go sends a URL's settings
// with every statement, which outranks the run's own SET, so the run's tag never
// comes back, yet the connection is native, as system.processes says, and the
// build goes on.
func TestIntegration_ARunOverAURLSettingItsTagBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := openWith(t, ch, "log_comment", "set in the url")

		if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
			t.Fatalf("Build with log_comment in the URL: %v", err)
		}
	})
}
