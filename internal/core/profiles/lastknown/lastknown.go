// Package lastknown fills the two columns that migration 022 added to
// distinct_id_activity_states, a person's last known place and client, in the rows
// the table's view wrote before it. Migration 023 runs it.
//
// It runs on a *sql.DB, the handle goose gives a Go migration, and doesn't import
// profiles, whose own tests import the test harness, which runs migration 023.
package lastknown

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	statesTable = "distinct_id_activity_states"
	statesView  = "distinct_id_activity_states_mv"

	// maxMemory caps the insert of one month. Past half of it, the insert goes on
	// on disk.
	maxMemory = 4 << 30
	// blockRows is how many people one block of that insert holds. ClickHouse makes
	// an empty state for each column that the insert leaves out, for every row of a
	// block, which in blocks of its own size takes more memory than the grouping.
	blockRows = 1 << 16
	// monthTimeout is how long one month may take. Without a deadline of its own the
	// driver gives a statement five minutes, and then sends it again.
	monthTimeout = 30 * time.Minute
	// insertPoll is how often Backfill looks whether the inserts have ended.
	insertPoll = 250 * time.Millisecond
)

// Tests shorten both.
var (
	// insertWait is how long Backfill waits for the inserts that run as it starts.
	insertWait = 2 * time.Minute
	// erasureMargin is how long before 022 changed the view the deletes start that
	// repeatErasures repeats.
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
func Backfill(ctx context.Context, db *sql.DB) error {
	if err := waitForInserts(ctx, db); err != nil {
		return err
	}
	months, err := eventMonths(ctx, db)
	if err != nil {
		return err
	}
	for _, from := range months {
		start := time.Now()
		if err := fillMonth(ctx, db, from); err != nil {
			return fmt.Errorf("fill in %s: %w", from.Format("2006-01"), err)
		}
		slog.InfoContext(ctx, "filled in the last known places and clients of a month",
			slog.String("month", from.Format("2006-01")), slog.Duration("took", time.Since(start).Round(time.Millisecond)))
	}
	return repeatErasures(ctx, db)
}

// waitForInserts waits until the inserts that run now have ended. An insert picks
// the view it writes to when it starts, so one that started before 022 changed the
// view still writes rows without the two columns, and its events are there to read
// only once it has ended. One that takes longer than insertWait isn't waited for:
// whoever is known only from it shows no place and client until their next visit.
func waitForInserts(ctx context.Context, db *sql.DB) error {
	running, err := runningInserts(ctx, db)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Reading system.processes takes a grant that nothing else here needs.
		slog.WarnContext(ctx, "can't tell which events are being written; waiting for as long as an insert may take",
			slog.Duration("wait", insertWait), slogx.Error(err))
		return sleep(ctx, insertWait)
	}
	for deadline := time.Now().Add(insertWait); len(running) > 0; {
		if time.Now().After(deadline) {
			slog.WarnContext(ctx, "inserts from before the change of the view are still running; going on without them",
				slog.Int("inserts", len(running)), slog.Duration("waited", insertWait))
			return nil
		}
		if err := sleep(ctx, insertPoll); err != nil {
			return err
		}
		if running, err = runningInserts(ctx, db, chq.In("query_id", running)); err != nil {
			return err
		}
	}
	return nil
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
func fillMonth(ctx context.Context, db *sql.DB, from time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, monthTimeout)
	defer cancel()
	_, err := db.ExecContext(ctx, fillQuery(from))
	return err
}

// fillQuery is the insert that fillMonth sends.
//
// It applies the deletes that wait on events as it reads them, so somebody whose
// erasure is under way isn't read. Among the deletes that wait on the activity table
// there can be one of retention's, which holds a query of its own and which
// ClickHouse refuses to apply that way. A row more or less there does no harm, so
// that table is read as it is. The query condition cache would remember for later
// reads what this one skipped.
func fillQuery(from time.Time) string {
	names, exprs := chq.LastKnownStates()
	return "INSERT INTO " + statesTable + " (project_id, distinct_id, bot, " + strings.Join(names, ", ") + `)
SELECT project_id, distinct_id, toUInt8(bot) AS bot, ` + strings.Join(exprs, ", ") + `
FROM events
WHERE occur_time >= ` + utcDateTime64(from) + " AND occur_time < " + utcDateTime64(from.AddDate(0, 1, 0)) + `
  AND ` + chq.SaysPlaceOrClient() + `
  AND (project_id, distinct_id, toUInt8(bot)) IN (
    SELECT project_id, distinct_id, bot FROM ` + statesTable + ` SETTINGS apply_mutations_on_fly = 0)
GROUP BY project_id, distinct_id, bot
SETTINGS apply_mutations_on_fly = 1, use_query_condition_cache = 0,
  ` + fmt.Sprintf("max_memory_usage = %d, max_bytes_before_external_group_by = %d, min_insert_block_size_rows = %d", maxMemory, maxMemory/2, blockRows)
}

// repeatErasures sends erasure's deletes on the activity table again. A delete
// leaves the rows that are written after it was queued, and fillMonth may have read
// somebody's events just before an erasure and written their row just after. Erasure
// finds its deletes by a marker in their text, so a request it hasn't completed
// waits for the repeated one as well.
//
// It takes the ones queued since 022 changed the view, whichever run this is, and in
// the hour before: a person's delete on events, which keeps fillMonth from reading
// them, is queued after the one here, and later still when a pass is cut off between
// the two. It leaves older ones alone, since somebody who came back after theirs would
// lose what they did since. Purge and retention look for rows themselves each time
// they run.
func repeatErasures(ctx context.Context, db *sql.DB) error {
	commands, err := column[string](ctx, db, chq.NewQuery().
		Select("DISTINCT command"). // a run before this one left copies
		From("system.mutations").
		Where(
			chq.RawCond("database = currentDatabase()"),
			chq.Eq("table", statesTable),
			chq.RawCond("position(command, '\\'erasure:') > 0"),
			chq.RawCond("create_time >= (SELECT metadata_modification_time FROM system.tables"+
				" WHERE database = currentDatabase() AND name = ?) - toIntervalSecond(?)", statesView, int64(erasureMargin.Seconds())),
		))
	if err != nil {
		return fmt.Errorf("list erasure's deletes: %w", err)
	}
	for _, command := range commands {
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+statesTable+" "+command+" SETTINGS mutations_sync = 0"); err != nil {
			return fmt.Errorf("repeat a delete of erasure's: %w", err)
		}
	}
	if len(commands) > 0 {
		slog.InfoContext(ctx, "repeated erasure's deletes", slog.Int("deletes", len(commands)))
	}
	return nil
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
