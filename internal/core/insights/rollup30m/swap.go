package rollup30m

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// A rebuild refuses with one of these, or with ErrBuildRunning, before it
// changes anything.
var (
	// ErrNotAtomic refuses a database whose engine isn't Atomic. An Ordinary one
	// can't exchange tables, and a Replicated one does it on every replica, while
	// the copy's rows are on the one that backfilled it.
	ErrNotAtomic = errors.New("a rebuild swaps a copy in only in an Atomic database")
	// ErrNotBuilt refuses a rollup with no finished build.
	ErrNotBuilt = errors.New("the rollup has no finished build to swap")
	// ErrNoRoom refuses a disk with less free space than twice the table.
	ErrNoRoom = errors.New("the disk lacks room for a copy of the rollup")
	// ErrNoModifyQuery refuses a user who can't point the live view at the
	// code's query, which step 5 does after the whole backfill.
	ErrNoModifyQuery = errors.New("the user can't ALTER VIEW MODIFY QUERY on the rollup's view")
	// ErrColumnsDiffer refuses a table whose columns aren't the code's.
	ErrColumnsDiffer = errors.New("the rollup's columns differ from the code's")
	// ErrBuildRunning refuses a build or rebuild while another holds the lock.
	ErrBuildRunning = errors.New("another build of the rollup is running")
	// ErrLockLost stops a build or rebuild whose lock no longer names it.
	ErrLockLost = errors.New("the run lost the rollup's lock")
	// ErrMutationFailing refuses, or stops, a rebuild over a table whose
	// unfinished mutation is failing, which it would wait on, and which holds
	// back every later delete.
	ErrMutationFailing = errors.New("a mutation on the table is failing")
	// ErrMutationsUnfinished stops a rebuild whose wait on a table's mutations
	// passed its bound.
	ErrMutationsUnfinished = errors.New("the table's mutations didn't finish")
	// ErrSwapped wraps a rebuild's error once its copy is known to be the live
	// table: the copy, built from events as each month's read found them, with
	// the deletes then queued on events left out, and floored on the deletes
	// made from the live table before the swap. The run stopped before it
	// caught the live table up on the deletes made after (step 8), or before it
	// dropped the old table (step 9). A rebuild that stops before the swap
	// returns no ErrSwapped, and neither does one that can't tell whether the
	// swap ran.
	ErrSwapped = errors.New("the rebuild swapped its copy in, then stopped")
)

// truncateWay ends the refusals that a rebuild in place gets past.
const truncateWay = "rebuild in place with --truncate, with PUG_ROLLUP_30M_ENABLED off on every server"

// ClickHouse's error codes for a table that exists, one that doesn't, a query
// past its max_execution_time or its max_memory_usage, and a DROP ... IF EMPTY
// of a table that holds rows.
const (
	tableAlreadyExists  = 57
	unknownTable        = 60
	timeoutExceeded     = 159
	memoryLimitExceeded = 241
	tableNotEmpty       = 705
)

// Tests stand in for these through export_test.go.
var (
	// unlockTimeout bounds dropping the lock once a run ends.
	unlockTimeout = 30 * time.Second
	// deleteWait bounds each of a rebuild's waits on a table's mutations: on
	// the live table's before the swap, on the copy's own deletes, and on the
	// old table's after it (waitMutations).
	deleteWait = 10 * time.Minute
	// afterStep runs after each of a rebuild's steps, with the step's number,
	// and an error from it stops the rebuild there.
	afterStep = func(int) error { return nil }
	// afterTake runs once a run has taken its lock, and an error from it stops
	// the run there.
	afterTake = func() error { return nil }
	// readSpace reads the free space a copy of table could take, and the table's
	// size.
	readSpace = diskSpace
	// readEngine reads the engine of the connection's database.
	readEngine = databaseEngine
	// checkGrant reports whether the user holds the privilege on the object,
	// such as "ALTER VIEW MODIFY QUERY ON t_mv".
	checkGrant = holdsGrant
	// readProfile reads what the user's profile lets a month's INSERT send.
	readProfile = userProfile
)

// holdsGrant runs CHECK GRANT, which needs no privilege of its own.
func holdsGrant(ctx context.Context, db querier, grant string) (bool, error) {
	var held uint8
	if err := db.QueryRowContext(ctx, "CHECK GRANT "+grant).Scan(&held); err != nil {
		return false, fmt.Errorf("check grant %s: %w", grant, err)
	}
	return held == 1, nil
}

// databaseEngine reads the engine of the connection's database.
func databaseEngine(ctx context.Context, db querier) (string, error) {
	var engine string
	if err := db.QueryRowContext(ctx, "SELECT engine FROM system.databases WHERE name = currentDatabase()").Scan(&engine); err != nil {
		return "", fmt.Errorf("read the database's engine: %w", err)
	}
	return engine, nil
}

// lockTable is the table whose existence marks a build or rebuild running.
func (r *Rollup) lockTable() string { return r.table + "_build_lock" }

// next names a rebuild's copy and the copy's view.
func (r *Rollup) next() into { return into{table: r.table + "_next", view: r.table + "_next_mv"} }

// CopyTable names the copy a rebuild fills and swaps in, which exists only
// while a rebuild runs, or after one was killed outright.
func (r *Rollup) CopyTable() string { return r.next().table }

// runLock is a run's hold on its rollup's lock, the lock table: a Memory table
// holding the time the run started and the run's id. A run creates it under a
// name of its own and renames it to the lock's, which fails while another run
// holds the lock (take). ClickHouse keeps no rows of a Memory table across a
// restart, so a run that a restart cut off leaves its lock empty, and the next
// run takes an empty lock over. A run checks before each step, and each month
// of its backfill, that the lock still names it (held), so a run that outlived
// the restart stops there instead of writing beside the one that took over.
//
// A Memory table's rows are on the server that wrote them alone, though a
// service of several servers, such as ClickHouse Cloud, shows the table on each.
// So the lock's comment names its server, the only one that can tell an emptied
// lock from a held one (refuseOtherServer) or whether the lock still names the
// run (connect).
type runLock struct {
	r *Rollup
	// conn is the run's connection, which takes and checks the lock.
	conn querier
	// db is the pool, which drops the lock.
	db *sql.DB
	// run is the run's id, and server the id of the server conn reaches.
	run, server string
	// staged is set while the run's staged lock may exist: from before take
	// creates it until it is renamed into place or dropped.
	staged bool
}

// newLock returns a run's hold on r's lock, under a new id, before it takes it.
func (r *Rollup) newLock(ctx context.Context, conn querier, db *sql.DB) (*runLock, error) {
	server, err := serverID(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", r.label, err)
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	return &runLock{r: r, conn: conn, db: db, run: hex.EncodeToString(id), server: server}, nil
}

// serverID reads the id of the server db reaches, which a restart keeps.
func serverID(ctx context.Context, db querier) (string, error) {
	var id string
	if err := db.QueryRowContext(ctx, "SELECT toString(serverUUID())").Scan(&id); err != nil {
		return "", fmt.Errorf("read the ClickHouse server's id: %w", err)
	}
	return id, nil
}

// takeTries bounds how many times take renames its lock into place: each try
// after the first follows a lock that was released or emptied in between.
const takeTries = 3

// take takes the rollup's lock, or refuses with ErrBuildRunning while another
// run holds it. It creates the run's lock full under a name of its own, the
// staged lock, then renames that to the lock's name. ClickHouse refuses a
// rename onto a table that exists, under the database's DDL lock and whatever
// create_if_not_exists says, so of two runs only one rename succeeds, and the
// lock's name never shows a lock still being filled. An empty lock is one a
// restart of ClickHouse emptied: taken on this server, take drops it IF EMPTY
// and renames its own into place. IF EMPTY keeps a lock that another run has
// renamed into place since, and that run holds it, so this one refuses. A run
// that refuses or fails drops its staged lock (release, if take can't).
func (l *runLock) take(ctx context.Context) (err error) {
	l.staged = true
	defer func() {
		if err != nil {
			// Where this fails, release drops it through a connection of its own.
			_ = l.dropStaged(ctx, l.conn)
		}
	}()
	if _, err := l.conn.ExecContext(ctx, "CREATE TABLE "+l.stagedTable()+" ENGINE = Memory COMMENT '"+l.server+
		"' AS SELECT now() AS started, '"+l.run+"' AS run"); err != nil {
		return fmt.Errorf("lock %s: %w", l.r.label, err)
	}
	var (
		run      string
		started  time.Time
		tookOver bool
	)
	for range takeTries {
		took, err := l.rename(ctx)
		if err != nil {
			return err
		}
		if took {
			if tookOver {
				slog.WarnContext(ctx, "took over the lock of "+l.r.label+", which a restart of ClickHouse emptied: the run that held it was cut off, and stops at its next step if it is still going",
					slog.String("lock", l.r.lockTable()))
			}
			return nil
		}
		var gone bool
		if run, started, gone, err = l.read(ctx); err != nil {
			return err
		}
		if gone {
			// Released since.
			continue
		}
		if run != "" {
			break
		}
		if err := l.refuseOtherServer(ctx); err != nil {
			return err
		}
		if _, err := l.conn.ExecContext(ctx, "DROP TABLE IF EXISTS IF EMPTY "+l.r.lockTable()); err != nil && !isCode(err, tableNotEmpty) {
			return fmt.Errorf("drop %s, which a restart of ClickHouse emptied: %w", l.r.lockTable(), err)
		}
		tookOver = true
	}
	since := "just now"
	if run != "" {
		since = "at " + started.UTC().Format(time.RFC3339)
	}
	return fmt.Errorf("%s: %w, started %s: if none is running, DROP TABLE %s and rerun",
		l.r.label, ErrBuildRunning, since, l.r.lockTable())
}

// stagedTable names the run's staged lock: its lock, under a name no other run
// takes, until take renames it into place.
func (l *runLock) stagedTable() string { return l.r.lockTable() + "_" + l.run }

// rename renames the run's staged lock to the lock's name, and reports false
// where the lock exists.
func (l *runLock) rename(ctx context.Context) (bool, error) {
	_, err := l.conn.ExecContext(ctx, "RENAME TABLE "+l.stagedTable()+" TO "+l.r.lockTable())
	switch {
	case err == nil:
		l.staged = false
		return true, nil
	case isCode(err, tableAlreadyExists):
		return false, nil
	default:
		return false, fmt.Errorf("lock %s: %w", l.r.label, err)
	}
}

// read reads which run the lock holds and when that run started: none where a
// restart of ClickHouse emptied it or another server holds its row, and gone
// where the lock no longer exists.
func (l *runLock) read(ctx context.Context) (run string, started time.Time, gone bool, err error) {
	err = l.conn.QueryRowContext(ctx, "SELECT run, started FROM "+l.r.lockTable()+" LIMIT 1").Scan(&run, &started)
	switch {
	case err == nil, errors.Is(err, sql.ErrNoRows):
		return run, started, false, nil
	case isCode(err, unknownTable):
		return "", time.Time{}, true, nil
	default:
		return "", time.Time{}, false, fmt.Errorf("read %s: %w", l.r.lockTable(), err)
	}
}

// dropStaged drops the run's staged lock, if take may have left it.
func (l *runLock) dropStaged(ctx context.Context, db querier) error {
	if !l.staged {
		return nil
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+l.stagedTable()); err != nil {
		return fmt.Errorf("drop %s: %w", l.stagedTable(), err)
	}
	l.staged = false
	return nil
}

// refuseOtherServer returns ErrBuildRunning if the lock, empty here, was taken
// on another server, whose run may be going on.
func (l *runLock) refuseOtherServer(ctx context.Context) error {
	var server string
	err := l.conn.QueryRowContext(ctx, "SELECT comment FROM system.tables WHERE database = currentDatabase() AND name = ?", l.r.lockTable()).Scan(&server)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Dropped since, by the run that held it.
		return nil
	case err != nil:
		return fmt.Errorf("read which server %s was taken on: %w", l.r.lockTable(), err)
	case server != l.server:
		return fmt.Errorf("%s: %w: %s was taken on another ClickHouse server, %q, the only one that shows which run holds it: if none is running, DROP TABLE %s and rerun",
			l.r.label, ErrBuildRunning, l.r.lockTable(), server, l.r.lockTable())
	}
	return nil
}

// held returns ErrLockLost unless the lock still names this run: ClickHouse
// restarted, which empties it, and another run may have taken it over, or
// someone dropped it.
func (l *runLock) held(ctx context.Context) error { return l.heldOn(ctx, l.conn) }

// heldOn is held, read through db.
func (l *runLock) heldOn(ctx context.Context, db querier) error {
	var n uint64
	err := db.QueryRowContext(ctx, "SELECT count() FROM "+l.r.lockTable()+" WHERE run = ?", l.run).Scan(&n)
	if err != nil && !isCode(err, unknownTable) {
		return fmt.Errorf("check the lock on %s: %w", l.r.label, err)
	}
	if n == 0 {
		return fmt.Errorf("%s: %w: %s no longer names this run, as after a restart of ClickHouse or a drop of the lock: rerun once no other run is going",
			l.r.label, ErrLockLost, l.r.lockTable())
	}
	return nil
}

// whileHeld runs f on one connection of the pool to the run's server (connect),
// once the lock, read on that connection, still names this run. The pool would
// send a statement whose reply was lost again, on another connection: a drop of
// the lock that ran would then drop a lock another run had taken since, and a
// restart of ClickHouse between the read and the drop would let another run take
// the lock, and the drop land after it. One connection fails at either instead,
// and the caller reads the lock again before it drops anything more.
func (l *runLock) whileHeld(ctx context.Context, f func(c *sql.Conn) error) error {
	c, err := l.connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := l.heldOn(ctx, c); err != nil {
		return err
	}
	return f(c)
}

// connect returns a connection of the pool to the server the run took its lock
// on. A URL can name several servers, and one address can have several behind
// it, and on any other the lock would look lost, so connect tries a new
// connection every second until one reaches the run's server or ctx is done.
func (l *runLock) connect(ctx context.Context) (*sql.Conn, error) {
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		c, err := l.db.Conn(ctx)
		if err != nil {
			return nil, fmt.Errorf("connect: %w", err)
		}
		server, err := serverID(ctx, c)
		if err == nil && server == l.server {
			return c, nil
		}
		// Discarded, since the pool would hand the same one out again: Raw closes a
		// connection its function calls bad.
		_ = c.Raw(func(any) error { return driver.ErrBadConn })
		_ = c.Close()
		if err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect to ClickHouse server %s, which the run went on: %w: the last connection reached server %s", l.server, ctx.Err(), server)
		case <-retry.C:
		}
	}
}

// release drops the lock if it still names this run, even once ctx is done, so
// a run that fails or is stopped leaves no lock. It goes through the pool, not
// the run's connection, which may have broken (run), each try on a connection
// of its own (whileHeld). It tries until unlockTimeout, so a run whose
// ClickHouse went away drops its lock once ClickHouse is back. A lock that no
// longer names the run, emptied by a restart or taken over, stays: the next run
// takes an empty one over. It then drops the run's staged lock, if take left
// it.
func (l *runLock) release(ctx context.Context) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	defer l.releaseStaged(ctx)
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		err := l.whileHeld(ctx, func(c *sql.Conn) error {
			_, err := c.ExecContext(ctx, "DROP TABLE IF EXISTS "+l.r.lockTable())
			return err
		})
		if err == nil || errors.Is(err, ErrLockLost) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("release the lock on %s, which refuses every later build unless a restart of ClickHouse empties it: once none runs, DROP TABLE %s: %w",
				l.r.label, l.r.lockTable(), err)
		case <-retry.C:
		}
	}
}

// releaseStaged drops the run's staged lock on the run's server, if take left
// it, or logs the drop to run. The table blocks no run, but stays until
// dropped.
func (l *runLock) releaseStaged(ctx context.Context) {
	if !l.staged {
		return
	}
	c, err := l.connect(ctx)
	if err == nil {
		err = l.dropStaged(ctx, c)
		_ = c.Close()
	}
	if err != nil {
		slog.WarnContext(ctx, "left the staged lock of "+l.r.label+", which blocks no run; drop it",
			slog.String("drop", "DROP TABLE IF EXISTS "+l.stagedTable()), slogx.Error(err))
	}
}

// cleanupContext returns the context a run cleans up under, which goes on
// though ctx is done, for unlockTimeout. It ends by a cancel, not a deadline:
// clickhouse-go sends a context's deadline on as max_execution_time, which a
// profile can forbid the user to change, and it stops a statement whose
// context is canceled as surely, closing its connection.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	timer := time.AfterFunc(unlockTimeout, cancel)
	return ctx, func() {
		timer.Stop()
		cancel()
	}
}

// isCode reports whether err is ClickHouse's exception with code.
func isCode(err error, code int32) bool {
	var ex *clickhouse.Exception
	return errors.As(err, &ex) && ex.Code == code
}

// Rebuild builds a copy of the rollup beside its table and swaps it in
// (numeric-rollup.md, section 6), so servers read a complete table under the
// rollup's name throughout and PUG_ROLLUP_30M_ENABLED stays on. It refuses,
// changing nothing, unless the database is Atomic, the rollup has a finished
// build, the user may point its view at a new query (ALTER VIEW MODIFY QUERY,
// which step 5 needs after the whole backfill), the disk has room for a copy,
// the table's columns are the code's, and no mutation on the table is failing.
// A rebuild that stops part way leaves readers a complete table, and from
// step 3 on drops the copy and its view on its way out, while the lock still
// names it (dropLeftCopy); a rerun never resumes it, but starts over. One that
// stops once the copy is the live table returns ErrSwapped. It takes the
// rollup's lock as Build does, and checks it before each step and each delete.
// It refuses opts.Truncate before it reads anything: a rebuild in place empties
// the table under its readers, and is Build's.
//
// Purge and retention go on deleting from the live table while a rebuild runs,
// and a delete reaches only the rows it finds when queued. The backfill reads
// events with the deletes queued on them applied. Before the swap, the rebuild
// waits for the live table's deletes, at most deleteWait, refusing a failing
// one at once, and deletes from the copy the rows they removed, read off the
// floors (floor.go), which holds only while purge and retention are a
// rollup's only deleters and delete it from the bottom. Once swapped, it does
// the same from the old table to the live one, without waiting for the
// deletes it queues there. The rows a delete removes between the two, should
// the run stop before it catches up, stay until purge or retention deletes
// them again.
func (r *Rollup) Rebuild(ctx context.Context, db *sql.DB, opts Options) error {
	if opts.Truncate {
		return fmt.Errorf("%s: a rebuild swaps a copy in and takes no truncate; Build with Truncate rebuilds in place", r.label)
	}
	if err := opts.check(r.label); err != nil {
		return err
	}
	return r.run(ctx, db, "rebuild", func(ctx context.Context, c *sql.Conn, l *runLock) error {
		s, err := r.settings(ctx, c, l, opts, true)
		if err != nil {
			return err
		}
		return r.swap(ctx, c, l, s)
	})
}

const (
	// copyStep is the swap's step that creates the copy and its view.
	copyStep = 3
	// exchangeStep is the swap's step that exchanges the copy in.
	exchangeStep = 7
)

// swap is Rebuild once the lock l is held: its nine steps, in order. Once
// step 3 has begun, a swap that fails drops the copy and its view on its way
// out (dropLeftCopy), and once the copy is the live table, wraps its error in
// ErrSwapped and logs it.
func (r *Rollup) swap(ctx context.Context, db querier, l *runLock, s settings) (err error) {
	next := r.next()
	var (
		cutover time.Time
		// f0 and f1 are the live table's floors once the backfill began and
		// once the copy was floored.
		f0, f1 floors
		// copyID is the copy's UUID, which an exchange carries with its rows.
		copyID string
		// exchanged is set once the exchange ran, unsure where it failed, which
		// leaves whether it swapped the tables unknown, and caughtUp once step 8
		// ran.
		exchanged, unsure, caughtUp bool
	)
	steps := []struct {
		done string
		run  func() error
	}{
		{"checked the rollup can be swapped", func() error { return r.refuseSwap(ctx, db) }},
		// No reader holds a copy an earlier run left, so it drops with SYNC,
		// freeing the room step 1 counted on.
		{"dropped an earlier rebuild's copy", func() error { return dropCopy(ctx, db, next, true) }},
		{"created the copy and its view", func() (err error) {
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+next.table+" AS "+r.table); err != nil {
				return fmt.Errorf("create %s: %w", next.table, err)
			}
			cutover, err = r.startView(ctx, db, next, s)
			return err
		}},
		// The floors are read once every insert stamped before the cutover has
		// committed, so they hold each project the backfill copies, and before
		// any month is read, so any delete that misses a month's read shows in
		// step 6.
		{"backfilled the copy", func() (err error) {
			if err := settle(ctx, cutover, s); err != nil {
				return err
			}
			if f0, err = readFloors(ctx, db, r.table); err != nil {
				return err
			}
			return r.backfillSettled(ctx, db, next, cutover, s)
		}},
		// Before the swap, so that the step likeliest to fail, on its grant, fails
		// before readers see any change. Every insert from here on is stamped
		// past the copy's cutover, so the live view needs none.
		{"gave the live view the code's query", func() error {
			if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.View()+" MODIFY QUERY "+r.viewQuery("")); err != nil {
				return fmt.Errorf("modify %s's query: %w", r.View(), err)
			}
			return nil
		}},
		{"deleted from the copy what was deleted from the live table", func() (err error) {
			f1, err = r.floorCopy(ctx, db, next, f0, cutover, s)
			return err
		}},
		// A view writes into whichever table holds its target's name, so the live
		// view now writes into the copy, and the copy's view into the old table.
		{"swapped the copy in", func() (err error) {
			if copyID, err = tableUUID(ctx, db, next.table); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, "EXCHANGE TABLES "+r.table+" AND "+next.table); err != nil {
				// No error says the exchange didn't run: a lost reply says nothing,
				// and ClickHouse can answer with an exception once the rename
				// committed, from the catalog work after it, which it doesn't undo.
				unsure = true
				return fmt.Errorf("exchange %s and %s: %w", r.table, next.table, err)
			}
			exchanged = true
			return nil
		}},
		{"deleted from the live table what was deleted from the old one", func() error {
			if err := r.catchUp(ctx, db, next, f1, cutover, s); err != nil {
				return err
			}
			caughtUp = true
			return nil
		}},
		// Reads that began before the swap may still hold the old table.
		{"dropped the old table", func() error { return dropCopy(ctx, db, next, false) }},
	}
	// begun is the last step this run began.
	begun := 0
	defer func() {
		if err == nil || begun < copyStep {
			return
		}
		// Before the exchange no reader holds the copy, so it drops with SYNC,
		// as step 2 drops one, freeing its room for the rerun's step 1.
		check := ""
		if unsure {
			check = copyID
		}
		if live := r.dropLeftCopy(ctx, l, begun < exchangeStep, check); live || exchanged {
			err = r.stoppedSwapped(ctx, caughtUp, err)
		}
	}()
	for i, step := range steps {
		if err := s.held(ctx); err != nil {
			return err
		}
		begun = i + 1
		if err := step.run(); err != nil {
			return err
		}
		slog.InfoContext(ctx, "rebuilding "+r.label+": "+step.done, slog.Int("step", i+1))
		if err := afterStep(i + 1); err != nil {
			return err
		}
	}
	return nil
}

// dropLeftCopy drops the copy and its view that a swap leaves when it fails once
// step 3 has begun. The view would otherwise write every insert into events a
// second time until a rerun dropped it: into the copy, or once the exchange ran,
// into the old table. It runs though ctx is done, and only while the lock still
// names the run, since one that lost it may be dropping another run's copy. It
// goes through the pool, since the run's own connection may have broken, on
// one connection of it to the run's server (whileHeld). The table drops with
// SYNC if sync is set (dropCopy). It logs what it dropped, or the drops to run
// once no run is going.
//
// check is set where the exchange failed, which leaves whether it ran unknown:
// it is the copy's UUID, which goes with its rows, and dropLeftCopy first reads
// the live table's to report whether the copy is live, which an unread UUID
// leaves unknown.
func (r *Rollup) dropLeftCopy(ctx context.Context, l *runLock, sync bool, check string) (live bool) {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	next := r.next()
	known := check == ""
	err := l.whileHeld(ctx, func(c *sql.Conn) error {
		if !known {
			id, err := tableUUID(ctx, c, r.table)
			if err != nil {
				return err
			}
			live, known = id == check, true
		}
		return dropCopy(ctx, c, next, sync)
	})
	if err != nil {
		slog.WarnContext(ctx, "left the copy of "+r.label+" and its view, which writes every insert into events into it; once no run is going, drop them, or rerun, which drops them first",
			slog.String("drop", "DROP VIEW IF EXISTS "+next.view+"; DROP TABLE IF EXISTS "+next.table+liftDropLimit), slogx.Error(err))
		if !known {
			slog.WarnContext(ctx, "the exchange failed, and whether it swapped the copy of "+r.label+" in is unknown: it did if the table's UUID is the copy's",
				slog.String("table", r.table), slog.String("copy_uuid", check))
		}
		return live
	}
	slog.InfoContext(ctx, "dropped the copy of "+r.label+" and its view, which the stopped rebuild left",
		slog.String("table", next.table), slog.String("view", next.view))
	return live
}

// stoppedSwapped returns the error of a rebuild that stopped once its copy was
// the live table, wrapped in ErrSwapped, and logs it as an error: readers see
// the copy, and unless it caught up (step 8), the rows deleted from the live
// table since its floors were read for the swap stay in it.
func (r *Rollup) stoppedSwapped(ctx context.Context, caughtUp bool, err error) error {
	err = fmt.Errorf("%s: %w: %w", r.label, ErrSwapped, err)
	msg := "rebuilding " + r.label + " swapped its copy in, then stopped before it dropped the old table"
	if !caughtUp {
		msg = "rebuilding " + r.label + " swapped its copy in, then stopped before it deleted from it the rows deleted from the old table since the floors were read; rerun the rebuild to delete them all: without a rerun, purge's next check deletes them again, and retention's next pass does only for an org whose retention length hasn't grown"
	}
	// The swap committed, so a stop that the caller's cancel caused is still the
	// rebuild's error to report.
	ctx = context.WithoutCancel(ctx)
	slog.ErrorContext(ctx, msg, slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}

// tableUUID reads table's UUID, which an exchange carries with its rows.
func tableUUID(ctx context.Context, db querier, table string) (string, error) {
	var id string
	if err := db.QueryRowContext(ctx,
		"SELECT toString(uuid) FROM system.tables WHERE database = currentDatabase() AND name = ?"+plainRead, table).Scan(&id); err != nil {
		return "", fmt.Errorf("read %s's UUID: %w", table, err)
	}
	return id, nil
}

// dropCopy drops a rebuild's copy, its view first, so no view is left writing
// into a missing table, which would fail every insert into events. The table
// drops with SYNC if sync is set, freeing its disk at once; SYNC waits for
// every read of the table to finish, so only a copy no reader holds takes it.
// Without it, ClickHouse keeps a dropped table's data for 8 minutes
// (database_atomic_delay_before_drop_table_sec). The drop lifts ClickHouse's
// limit on the size of a table it drops (liftDropLimit).
func dropCopy(ctx context.Context, db querier, next into, sync bool) error {
	if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+next.view); err != nil {
		return fmt.Errorf("drop %s: %w", next.view, err)
	}
	query := "DROP TABLE IF EXISTS " + next.table
	if sync {
		query += " SYNC"
	}
	if _, err := db.ExecContext(ctx, query+liftDropLimit); err != nil {
		return fmt.Errorf("drop %s: %w", next.table, err)
	}
	return nil
}

// refuseSwap returns a rebuild's refusal, if any: a database that isn't Atomic,
// no finished build, no ALTER VIEW MODIFY QUERY grant, too little room, columns
// that aren't the code's, or a failing mutation on the table, which step 6
// would wait on after the whole backfill.
func (r *Rollup) refuseSwap(ctx context.Context, db querier) error {
	engine, err := readEngine(ctx, db)
	if err != nil {
		return err
	}
	if engine != "Atomic" {
		return fmt.Errorf("%s: %w, and this one is %s: %s", r.label, ErrNotAtomic, engine, truncateWay)
	}
	built, err := r.built(ctx, db)
	if err != nil {
		return err
	}
	if !built {
		return fmt.Errorf("%s: %w: %s", r.label, ErrNotBuilt, truncateWay)
	}
	grant := "ALTER VIEW MODIFY QUERY ON " + r.View()
	held, err := checkGrant(ctx, db, grant)
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("%s: %w: GRANT %s to the user that rebuilds, or %s", r.label, ErrNoModifyQuery, grant, truncateWay)
	}
	free, size, err := readSpace(ctx, db, r.table)
	if err != nil {
		return err
	}
	// Step 2 drops a copy an earlier rebuild left, freeing its room.
	_, left, err := readSpace(ctx, db, r.next().table)
	if err != nil {
		return err
	}
	if free+left < 2*size {
		return fmt.Errorf("%s: %w: %d bytes free, %d more once an earlier rebuild's copy is dropped, and a copy of its %d bytes needs %d with its merges: %s",
			r.label, ErrNoRoom, free, left, size, 2*size, truncateWay)
	}
	if err := r.refuseColumns(ctx, db); err != nil {
		return err
	}
	if err := refuseFailing(ctx, db, r.table); err != nil {
		return fmt.Errorf("%s: %w", r.label, err)
	}
	return nil
}

// refuseColumns returns ErrColumnsDiffer unless the table holds the code's
// columns, by name and type in any order.
func (r *Rollup) refuseColumns(ctx context.Context, db querier) error {
	rows, err := db.QueryContext(ctx,
		"SELECT name, type FROM system.columns WHERE database = currentDatabase() AND table = ?"+plainRead, r.table)
	if err != nil {
		return fmt.Errorf("read %s's columns: %w", r.table, err)
	}
	defer func() { _ = rows.Close() }()
	live := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return fmt.Errorf("read %s's columns: %w", r.table, err)
		}
		live[name] = typ
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read %s's columns: %w", r.table, err)
	}
	var missing, extra, retyped []string
	for _, c := range r.columns {
		typ, ok := live[c.Name]
		switch {
		case !ok:
			missing = append(missing, c.Name+" "+c.Type)
		case typ != c.Type:
			retyped = append(retyped, c.Name+" from "+typ+" to "+c.Type)
		}
		delete(live, c.Name)
	}
	for name, typ := range live {
		extra = append(extra, name+" "+typ)
	}
	if len(missing)+len(extra)+len(retyped) == 0 {
		return nil
	}
	slices.Sort(extra)
	return fmt.Errorf("%s: %w: missing [%s], extra [%s], retyped [%s]: alter %s to the code's columns first, as a migration would",
		r.label, ErrColumnsDiffer, strings.Join(missing, ", "), strings.Join(extra, ", "), strings.Join(retyped, ", "), r.table)
}

// diskSpace reads the free space on the disks of table's storage policy, where
// a copy made with CREATE TABLE AS lands, and the size of table's active parts.
func diskSpace(ctx context.Context, db querier, table string) (free, size uint64, err error) {
	if err := db.QueryRowContext(ctx,
		"SELECT sum(bytes_on_disk) FROM system.parts WHERE database = currentDatabase() AND table = ? AND active"+plainRead,
		table).Scan(&size); err != nil {
		return 0, 0, fmt.Errorf("read %s's size: %w", table, err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT sum(free_space) FROM system.disks WHERE name IN (
		     SELECT arrayJoin(disks) FROM system.storage_policies WHERE policy_name = (
		         SELECT storage_policy FROM system.tables WHERE database = currentDatabase() AND name = ?))`+plainRead,
		table).Scan(&free); err != nil {
		return 0, 0, fmt.Errorf("read the free space on %s's disks: %w", table, err)
	}
	return free, size, nil
}
