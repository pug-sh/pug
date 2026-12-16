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

// inTurn dials its connectors in turn, and the last one ever after, as a pool
// does whose URL names several servers, or one address that several stand
// behind.
type inTurn struct {
	mu    sync.Mutex
	turns []sqldriver.Connector
}

func (d *inTurn) Connect(ctx context.Context) (sqldriver.Conn, error) {
	d.mu.Lock()
	next := d.turns[0]
	if len(d.turns) > 1 {
		d.turns = d.turns[1:]
	}
	d.mu.Unlock()
	return next.Connect(ctx)
}

func (d *inTurn) Driver() sqldriver.Driver { return d.turns[0].Driver() }

// openFaulty opens a database through faulty with fault. Its connections go to
// the databases of chs in turn, and to the last one ever after.
func openFaulty(t *testing.T, fault func(query string) (bool, error), chs ...*testutil.TestClickHouse) *sql.DB {
	t.Helper()
	dial := &inTurn{}
	for _, ch := range chs {
		opts, err := clickhouse.ParseDSN(ch.URL)
		if err != nil {
			t.Fatalf("parse %s: %v", ch.URL, err)
		}
		dial.turns = append(dial.turns, clickhouse.Connector(opts))
	}
	db := sql.OpenDB(&faulty{inner: dial, fault: fault})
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
// of its copy and the copy's view, each once it read which server it reached,
// and a rerun finishes. A rebuild whose reply to the exchange was lost reads
// whether the copy is the live table, which it is, and says so (ErrSwapped).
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
				{"reply lost on the lock's rename", &breakOnce{sub: "RENAME TABLE " + r.Table() + "_build_lock_", nth: 1, ran: true}, rebuild, false},
				{"broken before the lock's rename", &breakOnce{sub: "RENAME TABLE " + r.Table() + "_build_lock_", nth: 1}, build, false},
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

					err := c.run(ctx, r, openFaulty(t, c.at.fault, ch))
					if !errors.Is(err, sqldriver.ErrBadConn) {
						t.Fatalf("the run = %v, want it stopped by the broken connection", err)
					}
					if swapped := errors.Is(err, rollup30m.ErrSwapped); swapped != c.live {
						t.Errorf("the run = %v, swapped %t, want %t", err, swapped, c.live)
					}
					// A copy drops with SYNC before the exchange, when no reader holds it,
					// and once the exchange's reply is lost, after a read of which table
					// is live, either way past the size limit on a drop.
					cleanup := []string{"SELECT toString(serverUUID())", "DROP VIEW IF EXISTS " + r.Table() + "_next_mv",
						"DROP TABLE IF EXISTS " + r.Table() + "_next SETTINGS max_table_size_to_drop = 0",
						"DROP TABLE IF EXISTS " + r.Table() + "_next SYNC SETTINGS max_table_size_to_drop = 0"}
					for _, q := range c.at.after {
						uuidRead := c.live && strings.HasPrefix(q, "SELECT toString(uuid) FROM system.tables ")
						if !uuidRead && !strings.Contains(q, r.Table()+"_build_lock") && !slices.Contains(cleanup, q) {
							t.Errorf("the run went on after its connection broke: %s", q)
						}
					}
					if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", r.Table()+"_build_lock"); n != 0 {
						t.Errorf("the run left %d of a copy, the copy's view and its lock", n)
					}
					if n := stagedLocks(ctx, t, db, r); n != 0 {
						t.Errorf("the run left %d staged locks", n)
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

// TestIntegration_ARebuildThatCantDropItsCopySaysItSwapped loses the reply to a
// rebuild's exchange, which ran, then fails the drop of the copy's view on the
// way out. The rebuild read the live table's UUID before the drop, so it says
// the copy is live (ErrSwapped), and doesn't log that it can't tell. The drop it
// logs to run by hand lifts ClickHouse's limit on the size of a table it drops,
// as the rebuild's own drops do.
func TestIntegration_ARebuildThatCantDropItsCopySaysItSwapped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			logs := captureLogs(t)
			var (
				mu        sync.Mutex
				exchanged bool
			)
			faulty := openFaulty(t, func(query string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case !exchanged && strings.HasPrefix(query, "EXCHANGE TABLES "):
					exchanged = true
					return true, sqldriver.ErrBadConn
				case exchanged && strings.HasPrefix(query, "DROP VIEW IF EXISTS "+r.Table()+"_next_mv"):
					return false, errors.New("injected")
				}
				return true, nil
			}, ch)

			err := r.Rebuild(ctx, faulty, noWait)
			if !errors.Is(err, sqldriver.ErrBadConn) || !errors.Is(err, rollup30m.ErrSwapped) {
				t.Fatalf("Rebuild = %v, want it stopped by the lost reply, with the copy live", err)
			}
			if strings.Contains(logs.String(), "is unknown") {
				t.Errorf("the rebuild read which table is live, and logged that it can't tell:\n%s", logs)
			}
			if drop := "DROP TABLE IF EXISTS " + r.Table() + "_next SETTINGS max_table_size_to_drop = 0"; !strings.Contains(logs.String(), drop) {
				t.Errorf("the rebuild logged no %q to run by hand:\n%s", drop, logs)
			}
			matchesFreshBuild(ctx, t, db, r)
		})
	}
}

// TestIntegration_AServerErrorOnTheExchangeReadsWhichTableIsLive answers a
// rebuild's exchange with a server's exception, once after the exchange ran,
// as ClickHouse answers when its catalog work after the rename fails, and once
// in its place. An exception doesn't say the exchange didn't commit, so the
// rebuild reads which table is live either way: after it ran, the copy is,
// and the rebuild says so (ErrSwapped); in its place, the old table stays
// live, and the rebuild says nothing swapped.
func TestIntegration_AServerErrorOnTheExchangeReadsWhichTableIsLive(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			for _, c := range []struct {
				name string
				ran  bool
			}{{"after it ran", true}, {"in its place", false}} {
				t.Run(c.name, func(t *testing.T) {
					ch := testutil.SetupClickHouse(t)
					ctx := context.Background()
					db := open(t, ch)
					seedMonths(ctx, t, ch.Conn)
					if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
						t.Fatalf("Build: %v", err)
					}
					writeStaleRow(ctx, t, db, r)
					var (
						mu        sync.Mutex
						exchanged bool
					)
					faulty := openFaulty(t, func(query string) (bool, error) {
						mu.Lock()
						defer mu.Unlock()
						if !exchanged && strings.HasPrefix(query, "EXCHANGE TABLES ") {
							exchanged = true
							return c.ran, &clickhouse.Exception{Code: 241, Name: "MEMORY_LIMIT_EXCEEDED", Message: "injected"}
						}
						return true, nil
					}, ch)

					err := r.Rebuild(ctx, faulty, noWait)
					if _, ok := errors.AsType[*clickhouse.Exception](err); !ok {
						t.Fatalf("Rebuild = %v, want it stopped by the server's exception", err)
					}
					if swapped := errors.Is(err, rollup30m.ErrSwapped); swapped != c.ran {
						t.Errorf("Rebuild = %v, swapped %t, want %t", err, swapped, c.ran)
					}
					stale := count(ctx, t, db, "SELECT count() FROM "+r.Table()+" WHERE project_id = 'proj_stale'")
					if c.ran {
						matchesFreshBuild(ctx, t, db, r)
					} else if stale == 0 {
						t.Error("the live table lost its stale row: the old table isn't live")
					}
					noLeftovers(ctx, t, db, r)
				})
			}
		})
	}
}

// TestIntegration_ALostRenameSaysTheBuildMayHaveFinished loses the reply to a
// build's last statement, the rename that marks it finished, which ran. The
// build fails, since it can't know, and its error says it may have finished and
// how to tell: its view serves, and a rerun with Truncate would empty it. A
// rename ClickHouse refused finished nothing, and its error doesn't say so.
func TestIntegration_ALostRenameSaysTheBuildMayHaveFinished(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	refused := &clickhouse.Exception{Code: 57, Message: "injected"}
	for _, tc := range []struct {
		name  string
		ran   bool
		fault error
	}{
		{"reply lost", true, sqldriver.ErrBadConn},
		{"refused", false, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := openFaulty(t, func(query string) (bool, error) {
					if strings.HasPrefix(query, "RENAME TABLE "+r.Table()+"_mv_building") {
						return tc.ran, tc.fault
					}
					return true, nil
				}, ch)
				err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
				if !errors.Is(err, tc.fault) {
					t.Fatalf("Build = %v, want %v", err, tc.fault)
				}
				if got := strings.Contains(err.Error(), "may have finished"); got != tc.ran {
					t.Errorf("the error says the build may have finished: %t, want %t: %v", got, tc.ran, err)
				}
				mustBuilt(ctx, t, open(t, ch), r, tc.ran)
			})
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
		faulty := openFaulty(t, func(query string) (bool, error) {
			if strings.Contains(query, "DROP TABLE IF EXISTS "+lock) {
				return false, errors.New("injected")
			}
			return true, nil
		}, ch)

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
		faulty := openFaulty(t, func(query string) (bool, error) {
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
		}, ch)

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

// TestIntegration_ABrokenRunCleansUpOnItsOwnServer breaks a run's connection
// where the next connection reaches another server, whose tables say nothing of
// the run's: a build drops its lock, and a rebuild its copy, the copy's view and
// its lock, once a later connection reaches the run's server again. A build
// whose connections never do says that its lock stayed.
func TestIntegration_ABrokenRunCleansUpOnItsOwnServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			ch, other := testutil.SetupClickHouse(t), testutil.SetupClickHouseIST(t)
			ctx := context.Background()
			db := open(t, ch)
			seedMonths(ctx, t, ch.Conn)
			truncate := rollup30m.Options{Truncate: true, Wait: noWait.Wait}
			lock := r.Table() + "_build_lock"

			t.Run("build", func(t *testing.T) {
				at := &breakOnce{sub: "INSERT INTO " + r.Table() + " (", nth: 1, ran: true}
				if err := r.Build(ctx, openFaulty(t, at.fault, ch, other, ch), truncate); !errors.Is(err, sqldriver.ErrBadConn) {
					t.Fatalf("Build = %v, want it stopped by the broken connection", err)
				}
				if n := tablesNamed(ctx, t, db, lock); n != 0 {
					t.Fatal("the build left its lock")
				}
			})

			t.Run("rebuild", func(t *testing.T) {
				if err := r.Build(ctx, db, truncate); err != nil {
					t.Fatalf("Build: %v", err)
				}
				at := &breakOnce{sub: "INSERT INTO " + r.Table() + "_next (", nth: 1, ran: true}
				if err := r.Rebuild(ctx, openFaulty(t, at.fault, ch, other, ch), noWait); !errors.Is(err, sqldriver.ErrBadConn) {
					t.Fatalf("Rebuild = %v, want it stopped by the broken connection", err)
				}
				if n := tablesNamed(ctx, t, db, r.Table()+"_next", r.Table()+"_next_mv", lock); n != 0 {
					t.Fatalf("the rebuild left %d of its copy, the copy's view and its lock", n)
				}
			})

			t.Run("never reached again", func(t *testing.T) {
				rollup30m.SetUnlockTimeout(t, 1500*time.Millisecond)
				at := &breakOnce{sub: "INSERT INTO " + r.Table() + " (", nth: 1, ran: true}
				err := r.Build(ctx, openFaulty(t, at.fault, ch, other), truncate)
				if !errors.Is(err, sqldriver.ErrBadConn) || !strings.Contains(err.Error(), "DROP TABLE "+lock) {
					t.Fatalf("Build = %v, want the broken connection and DROP TABLE %s", err, lock)
				}
				if n := tablesNamed(ctx, t, db, lock); n != 1 {
					t.Errorf("%d locks remain on the run's server, want the one the error names", n)
				}
			})
		})
	}
}

// noProtocolCheck fails both ways a run tells its protocol: the read of
// system.processes (noProcessesGrant), and the change of
// allow_get_client_http_header, as a profile that locks the setting does, which
// readonly stands in for here.
var noProtocolCheck = clickhouse.Settings{
	"additional_table_filters": noProcessesGrant["additional_table_filters"],
	"readonly":                 1,
}

// TestIntegration_ARunNotKnownToBeNativeRefuses runs a build, a rebuild and a
// drop over ClickHouse's HTTP interface, where each statement is a request of
// its own, so a restart of ClickHouse between two goes unnoticed and a run could
// act after another run took its lock over. Each refuses before it takes the
// lock, and leaves the rollup's view the one it found: over a URL whose
// session_id makes its requests share a session too, and for a user who may not
// read system.processes. A run that can't tell its protocol at all refuses as
// well, over the native protocol included, and names both ways out.
func TestIntegration_ARunNotKnownToBeNativeRefuses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	session := url.Values{"session_id": {"one"}}
	native := []string{"clickhouse://"}
	waysOut := []string{"GRANT SELECT ON system.processes", "allow_get_client_http_header = 1"}
	for _, tc := range []struct {
		name     string
		native   bool
		query    url.Values
		settings clickhouse.Settings
		// names are what the refusal tells the operator to use.
		names []string
	}{
		{name: "HTTP", names: native},
		{name: "HTTP in a named session", query: session, names: native},
		{name: "HTTP without the grant", settings: noProcessesGrant, names: native},
		{name: "HTTP in a named session without the grant", query: session, settings: noProcessesGrant, names: native},
		{name: "HTTP with no way to tell", settings: noProtocolCheck, names: waysOut},
		{name: "native with no way to tell", native: true, settings: noProtocolCheck, names: waysOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				target := ch.HTTPURL
				if tc.native {
					target = ch.URL
				}
				runDB := openURL(t, target, tc.query)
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
						return r.Build(runCtx, runDB, rollup30m.Options{Truncate: true, Wait: noWait.Wait})
					}},
					{"rebuild", func() error { return r.Rebuild(runCtx, runDB, noWait) }},
					{"drop", func() error { return r.Drop(runCtx, runDB) }},
				} {
					err := run.run()
					if !errors.Is(err, rollup30m.ErrNotNative) {
						t.Errorf("%s = %v, want ErrNotNative", run.name, err)
						continue
					}
					for _, name := range tc.names {
						if !strings.Contains(err.Error(), name) {
							t.Errorf("the %s's refusal doesn't name %s: %v", run.name, name, err)
						}
					}
				}
				if n := tablesNamed(ctx, t, db, r.Table()+"_build_lock"); n != 0 {
					t.Error("a refused run left a lock")
				}
				if after := viewID(); after != before {
					t.Errorf("a refused run replaced %s", r.View())
				}
			})
		})
	}
}
