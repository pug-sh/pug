package rollup30m

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// A rebuild refuses with one of these, or with ErrBuildRunning, before it
// changes anything.
var (
	// ErrNoExchange refuses a database whose engine has no EXCHANGE TABLES.
	ErrNoExchange = errors.New("the database's engine can't exchange tables")
	// ErrNotBuilt refuses a rollup with no finished build.
	ErrNotBuilt = errors.New("the rollup has no finished build to swap")
	// ErrNoRoom refuses a disk with less free space than twice the table.
	ErrNoRoom = errors.New("the disk lacks room for a copy of the rollup")
	// ErrColumnsDiffer refuses a table whose columns aren't the code's.
	ErrColumnsDiffer = errors.New("the rollup's columns differ from the code's")
	// ErrBuildRunning refuses a build or rebuild while another holds the lock.
	ErrBuildRunning = errors.New("another build of the rollup is running")
)

// truncateWay ends the refusals that a rebuild in place gets past.
const truncateWay = "rebuild in place with --truncate, with PUG_ROLLUP_30M_ENABLED off on every server"

// tableAlreadyExists is ClickHouse's TABLE_ALREADY_EXISTS.
const tableAlreadyExists = 57

// unlockTimeout bounds dropping the lock once a run ends.
const unlockTimeout = 30 * time.Second

// Tests stand in for these through export_test.go.
var (
	// afterStep runs after each of a rebuild's steps, with the step's number,
	// and an error from it stops the rebuild there.
	afterStep = func(int) error { return nil }
	// readSpace reads the free space a copy of table could take, and the table's
	// size.
	readSpace = diskSpace
)

// lockTable is the table whose existence marks a build or rebuild running.
func (r *Rollup) lockTable() string { return r.table + "_build_lock" }

// next names a rebuild's copy and the copy's view.
func (r *Rollup) next() into { return into{table: r.table + "_next", view: r.table + "_next_mv"} }

// lock takes the rollup's lock by creating its lock table, which holds the time
// the run started. The create fails while another run holds the lock. lock
// returns the release, which drops the table even once ctx is done, so a run
// that fails or is stopped leaves no lock; one killed outright does, and the
// next run's refusal says to drop it by hand.
func (r *Rollup) lock(ctx context.Context, db *sql.DB) (release func() error, err error) {
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+r.lockTable()+" ENGINE = Memory AS SELECT now() AS started"); err != nil {
		var ex *clickhouse.Exception
		if !errors.As(err, &ex) || ex.Code != tableAlreadyExists {
			return nil, fmt.Errorf("lock %s: %w", r.label, err)
		}
		since := "at a time its lock doesn't hold"
		var started time.Time
		if err := db.QueryRowContext(ctx, "SELECT started FROM "+r.lockTable()).Scan(&started); err == nil {
			since = "at " + started.UTC().Format(time.RFC3339)
		}
		return nil, fmt.Errorf("%s: %w, started %s: if none is running, DROP TABLE %s and rerun",
			r.label, ErrBuildRunning, since, r.lockTable())
	}
	return func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+r.lockTable()); err != nil {
			return fmt.Errorf("release the lock on %s, which refuses every later build: DROP TABLE %s once none runs: %w",
				r.label, r.lockTable(), err)
		}
		return nil
	}, nil
}

// Rebuild builds a copy of the rollup beside its table and swaps it in
// (numeric-rollup.md, section 6), so servers read a complete table under the
// rollup's name throughout and PUG_ROLLUP_30M_ENABLED stays on. It refuses,
// changing nothing, unless the database can exchange tables, the rollup has a
// finished build, the disk has room for a copy, and the table's columns are the
// code's. A rebuild that stops part way leaves readers a complete table; a rerun
// never resumes it, but starts over. opts.Truncate is ignored: a rebuild in
// place is Build's.
func (r *Rollup) Rebuild(ctx context.Context, db *sql.DB, opts Options) (err error) {
	release, err := r.lock(ctx, db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	return r.swap(ctx, db, opts.settings(db))
}

// swap is Rebuild once the lock is held: its seven steps, in order.
func (r *Rollup) swap(ctx context.Context, db *sql.DB, s settings) error {
	next := r.next()
	var cutover time.Time
	steps := []struct {
		done string
		run  func() error
	}{
		{"checked the rollup can be swapped", func() error { return r.refuseSwap(ctx, db) }},
		{"dropped an earlier rebuild's copy", func() error { return dropCopy(ctx, db, next) }},
		{"created the copy and its view", func() (err error) {
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+next.table+" AS "+r.table); err != nil {
				return fmt.Errorf("create %s: %w", next.table, err)
			}
			cutover, err = r.startView(ctx, db, next, s)
			return err
		}},
		{"backfilled the copy", func() error { return r.backfill(ctx, db, next, cutover, s) }},
		// Before the swap, so that the step likeliest to fail, on its grant, fails
		// before readers see any change. Every insert from here on is stamped
		// past the copy's cutover, so the live view needs none.
		{"gave the live view the code's query", func() error {
			if _, err := db.ExecContext(ctx, "ALTER TABLE "+r.View()+" MODIFY QUERY "+r.viewQuery("")); err != nil {
				return fmt.Errorf("modify %s's query: %w", r.View(), err)
			}
			return nil
		}},
		// A view writes into whichever table holds its target's name, so the live
		// view now writes into the copy, and the copy's view into the old table.
		{"swapped the copy in", func() error {
			if _, err := db.ExecContext(ctx, "EXCHANGE TABLES "+r.table+" AND "+next.table); err != nil {
				return fmt.Errorf("exchange %s and %s: %w", r.table, next.table, err)
			}
			return nil
		}},
		{"dropped the old table and its view", func() error { return dropCopy(ctx, db, next) }},
	}
	for i, step := range steps {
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

// dropCopy drops a rebuild's copy, its view first, so no view is left writing
// into a missing table, which would fail every insert into events. Neither drop
// uses SYNC, which would wait for every read of the table to finish.
func dropCopy(ctx context.Context, db *sql.DB, next into) error {
	if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+next.view); err != nil {
		return fmt.Errorf("drop %s: %w", next.view, err)
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+next.table); err != nil {
		return fmt.Errorf("drop %s: %w", next.table, err)
	}
	return nil
}

// refuseSwap returns a rebuild's refusal, if any: no EXCHANGE TABLES, no
// finished build, too little room, or columns that aren't the code's.
func (r *Rollup) refuseSwap(ctx context.Context, db *sql.DB) error {
	var engine string
	if err := db.QueryRowContext(ctx, "SELECT engine FROM system.databases WHERE name = currentDatabase()").Scan(&engine); err != nil {
		return fmt.Errorf("read the database's engine: %w", err)
	}
	if engine != "Atomic" && engine != "Replicated" {
		return fmt.Errorf("%s: %w (%s): %s", r.label, ErrNoExchange, engine, truncateWay)
	}
	built, err := r.Built(ctx, db)
	if err != nil {
		return err
	}
	if !built {
		return fmt.Errorf("%s: %w: %s", r.label, ErrNotBuilt, truncateWay)
	}
	free, size, err := readSpace(ctx, db, r.table)
	if err != nil {
		return err
	}
	if free < 2*size {
		return fmt.Errorf("%s: %w: %d bytes free, and a copy of its %d bytes needs %d with its merges: %s",
			r.label, ErrNoRoom, free, size, 2*size, truncateWay)
	}
	return r.refuseColumns(ctx, db)
}

// refuseColumns returns ErrColumnsDiffer unless the table holds the code's
// columns, by name and type in any order.
func (r *Rollup) refuseColumns(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx,
		"SELECT name, type FROM system.columns WHERE database = currentDatabase() AND table = ?", r.table)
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
func diskSpace(ctx context.Context, db *sql.DB, table string) (free, size uint64, err error) {
	if err := db.QueryRowContext(ctx,
		"SELECT sum(bytes_on_disk) FROM system.parts WHERE database = currentDatabase() AND table = ? AND active",
		table).Scan(&size); err != nil {
		return 0, 0, fmt.Errorf("read %s's size: %w", table, err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT sum(free_space) FROM system.disks WHERE name IN (
		     SELECT arrayJoin(disks) FROM system.storage_policies WHERE policy_name = (
		         SELECT storage_policy FROM system.tables WHERE database = currentDatabase() AND name = ?))`,
		table).Scan(&free); err != nil {
		return 0, 0, fmt.Errorf("read the free space on %s's disks: %w", table, err)
	}
	return free, size, nil
}
