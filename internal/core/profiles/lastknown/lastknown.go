// Package lastknown fills in columns that a migration added to
// distinct_id_activity_states, in the rows the table's view wrote before it. Backfill
// is for 022's, a person's last known place and client, and migration 023 runs it.
// BackfillActive is for 025's, which tell active events from passive ones, and
// migration 026 runs it.
//
// It runs on a *sql.DB, the handle goose gives a Go migration, and doesn't import
// profiles, whose own tests import the test harness, which runs migration 023.
package lastknown

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	statesTable = "distinct_id_activity_states"
	statesView  = "distinct_id_activity_states_mv"

	// everybody is the WHERE of whoever there is to fill in.
	everybody = ""

	// fillStart is how each insert of a backfill starts.
	fillStart = "INSERT INTO " + statesTable + " "

	// maxMemory caps each insert. Past half of it, the insert goes on on disk.
	maxMemory = 4 << 30
	// blockRows is how many people one block of an insert holds. ClickHouse makes
	// an empty state for each column that the insert leaves out, for every row of a
	// block, which in blocks of its own size takes more memory than the grouping.
	blockRows = 1 << 16
	// fillTimeout is how long each insert may take. Without a deadline of its own the
	// driver gives a statement five minutes, and then sends it again.
	fillTimeout = 30 * time.Minute
	// insertPoll is how often a backfill looks whether the inserts have ended.
	insertPoll = 250 * time.Millisecond
	// takeBackTimeout is how long takeBack may take, with the wait before it.
	takeBackTimeout = 5 * time.Minute
	// takeBackLength is how long a statement of takeBack's may be, in bytes. It holds
	// the condition of a delete of erasure's twice, and ClickHouse lists one with up to
	// twice the 128 KiB it was sent with.
	takeBackLength = 1 << 20
)

// Tests shorten both.
var (
	// insertWait is how long a backfill waits for the inserts that run as it starts.
	insertWait = 2 * time.Minute
	// erasureMargin is how long before the view changed the oldest deletes were queued
	// that count for erasures.
	erasureMargin = time.Hour
)

// Backfill gives everybody in distinct_id_activity_states the last known place and
// client that their events hold, a UTC month of events at a time. For each person
// with either it adds a row with the two columns alone, which merges into theirs and
// leaves the counts as they are. It adds none for somebody without a row, since a
// place alone would list them as a person who did nothing.
//
// Events may come in all the while. The view that 022 left takes theirs, and what
// both write stays the same, so Backfill can run again whenever it was cut off.
// People may be erased all the while too, and takeBack removes what was written for
// them after that.
func Backfill(ctx context.Context, db *sql.DB) error {
	erased := erasures{}
	names, exprs := chq.LastKnownStates()
	failed := pass{"last known places and clients", names, exprs, chq.SaysPlaceOrClient(), everybody}.run(ctx, db, erased)

	undo := make([]string, len(names))
	for i, name := range names {
		undo[i] = emptied(name)
	}
	return finish(ctx, db, failed, erased, undo)
}

// emptied is how an UPDATE takes everything out of a column.
func emptied(column string) string {
	return column + " = defaultValueOfArgumentType(" + column + ")"
}

// finish ends a backfill, which failed with failed unless that is nil. It takes back
// what was written for the erased, with the assignments in undo.
func finish(ctx context.Context, db *sql.DB, failed error, erased erasures, undo []string) error {
	// The rows of the erased don't wait for a run that fills in every month, and ctx may
	// have ended, which is one way for a month to fail.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), takeBackTimeout)
	defer cancel()
	if failed != nil {
		// An insert that was cut off goes on for a moment on the server, and may still write.
		left, err := insertsLeft(ctx, db, chq.RawCond("startsWith(query, ?)", fillStart))
		if err != nil || left > 0 {
			slog.WarnContext(ctx, "the backfill's insert may still be running; the next run takes back what it writes from now on",
				slog.Int("inserts", left), slogx.Error(err))
		}
	}
	return errors.Join(failed, takeBack(ctx, db, erased, undo))
}

// pass is one run through the events, which fills in some columns.
type pass struct {
	// what it fills in, in words.
	what string
	// names are the columns, and exprs what the view computes them with.
	names, exprs []string
	// events holds for the events that it reads.
	events string
	// people is the WHERE of a row of whoever it fills in.
	people string
}

// run waits for the inserts that run now and then fills in the months of events, one
// after the other. Before each it notes erasure's deletes in erased, since ClickHouse
// lists only the last 100 finished changes of a table.
func (p pass) run(ctx context.Context, db *sql.DB, erased erasures) error {
	if err := waitForInserts(ctx, db); err != nil {
		return err
	}
	months, err := eventMonths(ctx, db)
	if err != nil {
		return err
	}
	for _, from := range months {
		if err := erased.note(ctx, db); err != nil {
			return err
		}
		start := time.Now()
		if err := p.fillMonth(ctx, db, from); err != nil {
			return fmt.Errorf("fill in the %s of %s: %w", p.what, from.Format("2006-01"), err)
		}
		slog.InfoContext(ctx, "filled in a month of events", slog.String("what", p.what),
			slog.String("month", from.Format("2006-01")), slog.Duration("took", time.Since(start).Round(time.Millisecond)))
	}
	return nil
}

// waitForInserts waits until the inserts that run now have ended. An insert picks
// the view it writes to when it starts, so one that started before the view changed
// still writes rows without the new columns, and its events are there to read only
// once it has ended. One that takes longer than insertWait isn't waited for: whoever
// is known only from it shows less than their events say until their next visit.
func waitForInserts(ctx context.Context, db *sql.DB) error {
	left, err := insertsLeft(ctx, db)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		// Reading system.processes takes a grant that nothing else here needs.
		slog.WarnContext(ctx, "can't tell which events are being written; waiting for as long as an insert may take",
			slog.Duration("wait", insertWait), slogx.Error(err))
		return sleep(ctx, insertWait)
	case left > 0:
		slog.WarnContext(ctx, "inserts from before the backfill are still running; going on without them",
			slog.Int("inserts", left), slog.Duration("waited", insertWait))
	}
	return nil
}

// insertsLeft waits until the inserts that run now and meet conds have ended, for
// insertWait at most, and returns how many of them haven't.
func insertsLeft(ctx context.Context, db *sql.DB, conds ...chq.Condition) (int, error) {
	running, err := runningInserts(ctx, db, conds...)
	for deadline := time.Now().Add(insertWait); err == nil && len(running) > 0 && time.Now().Before(deadline); {
		if err = sleep(ctx, insertPoll); err == nil {
			running, err = runningInserts(ctx, db, chq.In("query_id", running))
		}
	}
	return len(running), err
}

// runningInserts lists the inserts into this database that have started and not
// ended, by query id: INSERT queries, and the flushes of async inserts. A flush runs
// in the server's default database, and its query names the table it writes.
func runningInserts(ctx context.Context, db *sql.DB, conds ...chq.Condition) ([]string, error) {
	ids, err := column[string](ctx, db, chq.NewQuery().
		Select("query_id").
		From("system.processes").
		Where(append(conds,
			chq.In("query_kind", []string{"Insert", "AsyncInsertFlush"}),
			chq.RawCond("(current_database = currentDatabase() OR position(query, currentDatabase()) > 0)"),
		)...))
	if err != nil {
		return nil, fmt.Errorf("list the running inserts: %w", err)
	}
	return ids, nil
}

// eventMonths lists the first instants of the UTC months that events are from,
// oldest first.
func eventMonths(ctx context.Context, db *sql.DB) ([]time.Time, error) {
	months, err := column[uint32](ctx, db, chq.NewQuery().
		Select("DISTINCT toYYYYMM(occur_time, 'UTC') AS month").
		From("events"). // puglint:exempt (every project's people are filled in)
		OrderBy("month"))
	if err != nil {
		return nil, fmt.Errorf("list the months of events: %w", err)
	}
	firsts := make([]time.Time, len(months))
	for i, m := range months {
		firsts[i] = time.Date(int(m/100), time.Month(m%100), 1, 0, 0, 0, 0, time.UTC)
	}
	return firsts, nil
}

// fillMonth adds what one UTC month of events says, the one that starts at from.
func (p pass) fillMonth(ctx context.Context, db *sql.DB, from time.Time) error {
	return fill(ctx, db, p.fillQuery(from))
}

// fill sends one insert of a backfill.
func fill(ctx context.Context, db *sql.DB, query string) error {
	ctx, cancel := context.WithTimeout(ctx, fillTimeout)
	defer cancel()
	_, err := db.ExecContext(ctx, query)
	return err
}

// fillSettings are the limits that each insert of a backfill gets.
func fillSettings() string {
	return fmt.Sprintf("max_memory_usage = %d, max_bytes_before_external_group_by = %d, min_insert_block_size_rows = %d", maxMemory, maxMemory/2, blockRows)
}

// fillQuery is the insert that fillMonth sends.
//
// It applies the deletes that wait on events as it reads them, so somebody whose
// erasure is under way isn't read. Among the deletes that wait on the activity table
// there can be one of retention's, which holds a query of its own and which
// ClickHouse refuses to apply that way. A row more or less there does no harm, so
// that table is read as it is. The query condition cache would remember for later
// reads what this one skipped.
func (p pass) fillQuery(from time.Time) string {
	return fillStart + "(project_id, distinct_id, bot, " + strings.Join(p.names, ", ") + `)
SELECT project_id, distinct_id, toUInt8(bot) AS bot, ` + strings.Join(p.exprs, ", ") + `
FROM events
WHERE occur_time >= ` + utcDateTime64(from) + " AND occur_time < " + utcDateTime64(from.AddDate(0, 1, 0)) + `
  AND ` + p.events + `
  AND (project_id, distinct_id, toUInt8(bot)) IN ` + keysOf(p.people) + `
GROUP BY project_id, distinct_id, bot
SETTINGS apply_mutations_on_fly = 1, use_query_condition_cache = 0, ` + fillSettings()
}

// keysOf is the set of the keys of the rows that where selects, for an IN.
func keysOf(where string) string {
	return "(SELECT project_id, distinct_id, bot FROM " + statesTable + where + " SETTINGS apply_mutations_on_fly = 0)"
}

// erasures are the conditions of deletes that erasure queued on the activity table.
// Each names the people of one delete, and ends with its marker.
type erasures map[string]struct{}

// note adds the deletes that ClickHouse lists now, of those queued since the view
// changed or in the hour before. A person's delete on events, which keeps fillMonth
// from reading them, is queued after the one here, and later still when a pass is cut
// off between the two. An earlier run of the backfill can have left rows as well, so
// it is the view's change that counts and not the start of this run. Older deletes are
// left alone, since somebody who came back after theirs would lose what they have now.
func (e erasures) note(ctx context.Context, db *sql.DB) error {
	commands, err := column[string](ctx, db, chq.NewQuery().
		Select("command").
		From("system.mutations").
		Where(
			chq.RawCond("database = currentDatabase()"),
			chq.Eq("table", statesTable),
			chq.RawCond("create_time >= (SELECT metadata_modification_time FROM system.tables"+
				" WHERE database = currentDatabase() AND name = ?) - toIntervalSecond(?)", statesView, int64(erasureMargin.Seconds())),
		))
	if err != nil {
		return fmt.Errorf("list the activity table's deletes: %w", err)
	}
	for _, command := range commands {
		if who, ok := erasedBy(command); ok {
			e[who] = struct{}{}
		}
	}
	return nil
}

// erasureCondition finds the condition of a delete of erasure's, up to the marker, which
// no identifier can pose as, since its quotes are escaped. What takeBack sends has the
// same condition, so it adds nothing to erasures.
var erasureCondition = regexp.MustCompile(` WHERE (.*\('erasure:[^']+' != ''\))`)

// erasedBy is erasure's condition in command, a line of system.mutations.
func erasedBy(command string) (who string, ok bool) {
	m := erasureCondition.FindStringSubmatch(command)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// takeBack removes what a backfill wrote for the people whom erased names, or a delete
// that erasure has queued since. A delete leaves the rows that are written after it was
// queued, and fillMonth may have read somebody's events just before an erasure and
// written their row just after.
//
// Sending the delete again would also take what they have done since, if they came
// back. So takeBack undoes what was written in all of their rows, as ClickHouse may
// have merged a row of the backfill's into a newer one, and deletes those that count
// no event, which only a backfill writes. Backfill empties its two columns, so somebody
// who came back shows no place and client until their next event with one.
//
// It is one change to ClickHouse, whose two parts both carry the marker of erasure's
// delete. A request that still waits for that delete waits for this as well. Purge and
// retention look for rows themselves each time they run.
//
// Each statement stands on its own, so an error doesn't stop the rest. It still fails the
// migration, and the next run starts over.
func takeBack(ctx context.Context, db *sql.DB, erased erasures, undo []string) error {
	failed := erased.note(ctx, db)
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_query_size": takeBackLength}))
	for who := range erased {
		if _, err := db.ExecContext(ctx, takeBackQuery(who, undo)); err != nil {
			failed = errors.Join(failed, fmt.Errorf("take back what was written for the erased: %w", err))
		}
	}
	if failed == nil && len(erased) > 0 {
		slog.InfoContext(ctx, "took back what was written for the erased", slog.Int("deletes", len(erased)))
	}
	return failed
}

// takeBackQuery is the statement that takeBack sends for the people whom who names.
func takeBackQuery(who string, undo []string) string {
	return "ALTER TABLE " + statesTable + " UPDATE " + strings.Join(undo, ", ") + " WHERE " + who +
		", DELETE WHERE " + who + " AND finalizeAggregation(total_events_state) = 0 SETTINGS mutations_sync = 0"
}

// column runs a query of one column and returns its values.
func column[T any](ctx context.Context, db *sql.DB, q *chq.Query) ([]T, error) {
	query, args, err := q.Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	return values, rows.Err()
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// utcDateTime64 renders t, the first instant of a month, as occur_time's type. A
// whole-second toDateTime bound would lose events of a month's last second, by which
// ClickHouse prunes parts as if the bound were a second earlier.
func utcDateTime64(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format(time.DateTime) + "', 3, 'UTC')"
}
