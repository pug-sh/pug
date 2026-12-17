package rollup30m

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
)

// A rebuild's copy holds what events held when its backfill read each month,
// while purge and retention go on deleting from the live table, and a delete
// reaches only the parts that exist when it is queued: swapped in, the copy
// would bring the deleted rows back. A rebuild finds those deletes off the
// live table's floors, each project's lowest bucket, and reads off events how
// far each reached (numeric-rollup.md, section 6). It rests on this: only purge
// and retention delete from a 30-minute rollup, purge every row of a project
// and retention every row of one below its cut, the first of a UTC month; and
// a rollup never loses a row in a merge, since migrations 018 and 021 make
// both AggregatingMergeTree with no TTL. So a floor rises only past a cut, and
// a project leaves only by purge: the floors find the projects that lost rows,
// and below where. Every row of a rollup comes from one of events, which purge
// and retention delete from too, first unless another delete keeps events
// busy, so the rows they took are gone from a read of events that applies the
// deletes still running on it. That read starts at the month of the project's
// lowest bucket in the table the rebuild deletes from, the copy or, once
// swapped in, the live table, so at or below every row that table holds, and
// the rebuild deletes only rows below the month of the first row it finds,
// where events holds none of the project's: the copy keeps every row events
// still holds, as a delete that skipped a busy events leaves them, and
// retention's or purge's next pass deletes them from both. A new way of
// deleting from a rollup, or an engine or TTL that drops rows in a merge,
// would raise floors no cut raised, and needs this revisited.

// floors maps each project to its floor in a rollup table: its lowest bucket.
type floors map[string]time.Time

// readFloors reads table's floors as its parts hold them, with no unfinished
// delete applied (plainRead).
func readFloors(ctx context.Context, db querier, table string) (floors, error) {
	rows, err := db.QueryContext(ctx, "SELECT project_id, min(bucket) FROM "+table+" GROUP BY project_id"+plainRead)
	if err != nil {
		return nil, fmt.Errorf("read %s's floors: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	f := floors{}
	for rows.Next() {
		var (
			project string
			floor   time.Time
		)
		if err := rows.Scan(&project, &floor); err != nil {
			return nil, fmt.Errorf("read %s's floors: %w", table, err)
		}
		f[project] = floor.UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s's floors: %w", table, err)
	}
	return f, nil
}

// monthStart returns the first instant of t's UTC month.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// bucketOf returns the 30-minute UTC bucket t falls in.
func bucketOf(t time.Time) time.Time { return t.UTC().Truncate(30 * time.Minute) }

// risen returns the projects of before whose rows a delete removed from the
// table since, each with the bucket below which the table lost them, which
// lowerToEvents lowers where events still holds rows. A floor that rose past a
// UTC month start was cut there or later, so the rows below the start of its
// new month are gone from the table; a project gone was purged, so every row
// is. Each bound is capped at limit, the cutover's bucket, where the rows of
// events inserted during the rebuild begin. A floor that fell, as a late event
// lowers it, or rose within a month, which no cut does, maps to none, and so
// does a project new since before.
func risen(before, after floors, limit time.Time) map[string]time.Time {
	out := map[string]time.Time{}
	for project, floor := range before {
		bound := limit
		if now, ok := after[project]; ok {
			if bound = monthStart(now); !bound.After(floor) {
				continue
			}
		}
		if bound.After(limit) {
			bound = limit
		}
		out[project] = bound
	}
	return out
}

// eventsRead is the SETTINGS clause of the rebuild's reads of events' floors:
// as the backfill does, each applies the deletes still running on events,
// leaves the query condition cache alone, which such a read fills with
// granules it read as empty, and throws past a limit (plainRead).
var eventsRead = "\nSETTINGS apply_mutations_on_fly = 1, use_query_condition_cache = 0, " + throwOnOverflow

// lowerToEvents lowers each of bounds, which risen read off a table's floors
// before the deletes and since, to the start of the UTC month of the
// project's first row in events from the start of the month of its lowest
// bucket in table, the one the rebuild deletes from, where that row is below
// the bound (keepEvents). The read so starts at or below every row table
// holds, and each row the rebuild deletes is below the month of the first row
// it finds, where events holds no row of the project. A project that table
// holds no row of has nothing to delete, and leaves bounds. The rows a cut or
// a purge took from events are gone from the read, which applies the deletes
// still running on events, so a bound moves only where the live table lost
// rows events still holds, to a delete that skipped a busy events, or lacked
// them, as a month an INSERT straddling an exchange wrote to the old table.
// It reads events a chunk of projects at a time, over a range that holds each
// one's own (eventsRange). A late event that reaches table after the read,
// older than its project's bound, goes with the rows below it when the delete
// is queued, though events holds it: the read can't see it.
func lowerToEvents(ctx context.Context, db querier, table string, bounds map[string]time.Time) (map[string]time.Time, error) {
	lowest, err := readFloors(ctx, db, table)
	if err != nil {
		return nil, err
	}
	held := map[string]time.Time{}
	for project, bound := range bounds {
		if _, ok := lowest[project]; ok {
			held[project] = bound
		}
	}
	first := floors{}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(held)), deleteChunk) {
		from, to := eventsRange(lowest, held, ids)
		f, err := eventsFloors(ctx, db, ids, from, to)
		if err != nil {
			return nil, err
		}
		maps.Copy(first, f)
	}
	return keepEvents(held, first), nil
}

// eventsRange returns the range of occur_time a rebuild reads events over for
// ids: from the start of the UTC month of their lowest bucket in the table it
// deletes from, as lowest holds them, to their highest bound, so it holds each
// one's own range.
func eventsRange(lowest floors, bounds map[string]time.Time, ids []string) (from, to time.Time) {
	for i, id := range ids {
		start, bound := monthStart(lowest[id]), bounds[id]
		if i == 0 || start.Before(from) {
			from = start
		}
		if i == 0 || bound.After(to) {
			to = bound
		}
	}
	return from, to
}

// keepEvents returns bounds, each lowered to the start of the UTC month of the
// project's first row in events, as first holds it, where that row is below
// the bound. first is read over a whole chunk's range, so its row can lie at or
// past the bound, which lowers nothing, or below the month of the project's
// lowest bucket in the table the rebuild deletes from, as a late event's can:
// the bound then falls below that month too, and the rebuild deletes less,
// keeping only rows events holds.
func keepEvents(bounds map[string]time.Time, first floors) map[string]time.Time {
	out := make(map[string]time.Time, len(bounds))
	for project, bound := range bounds {
		if f, ok := first[project]; ok && f.Before(bound) {
			bound = monthStart(f)
		}
		out[project] = bound
	}
	return out
}

// eventsFloors reads, for each of projects, its first occur_time in events in
// [from, to), with the deletes still running on events applied (eventsRead).
// A project with no row there maps to none.
func eventsFloors(ctx context.Context, db querier, projects []string, from, to time.Time) (floors, error) {
	f := floors{}
	if len(projects) == 0 {
		return f, nil
	}
	s := eventsFloorsStmt(projects, from, to)
	rows, err := db.QueryContext(ctx, s.query, s.args...)
	if err != nil {
		return nil, fmt.Errorf("read events' floors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			project string
			ms      int64
		)
		if err := rows.Scan(&project, &ms); err != nil {
			return nil, fmt.Errorf("read events' floors: %w", err)
		}
		f[project] = time.UnixMilli(ms).UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read events' floors: %w", err)
	}
	return f, nil
}

// eventsFloorsStmt is eventsFloors' read. Its bounds, whole seconds as month
// starts and buckets are, go as Unix seconds, as the deletes' do: occur_time
// has no zone, so a bound in text would be read in the server's. They compare
// as DateTime64, as the backfill's do (backfillQuery).
func eventsFloorsStmt(projects []string, from, to time.Time) stmt {
	args := make([]any, 0, len(projects)+2)
	for _, p := range projects {
		args = append(args, p)
	}
	return stmt{
		query: "SELECT project_id, toUnixTimestamp64Milli(min(occur_time)) FROM events WHERE project_id IN (" +
			strings.Repeat("?, ", len(projects)-1) + "?) AND occur_time >= toDateTime64(?, 3, 'UTC') AND occur_time < toDateTime64(?, 3, 'UTC')" +
			" GROUP BY project_id" + eventsRead,
		args: append(args, from.Unix(), to.Unix()),
	}
}

// stmt is a statement and its arguments.
type stmt struct {
	query string
	args  []any
}

// deleteChunk caps the projects of one delete, as retention caps its own, so
// the statement stays far inside max_query_size, 256 KiB by default.
const deleteChunk = 1000

// deleteStatements returns the deletes from table of each project's rows below
// its bound: one statement per bound and chunk projects, in order of bound and
// project, each queued without waiting for it (mutations_sync = 0).
func deleteStatements(table string, bounds map[string]time.Time, chunk int) []stmt {
	byBound := map[int64][]string{}
	for project, bound := range bounds {
		byBound[bound.Unix()] = append(byBound[bound.Unix()], project)
	}
	var out []stmt
	for _, bound := range slices.Sorted(maps.Keys(byBound)) {
		projects := byBound[bound]
		slices.Sort(projects)
		for ids := range slices.Chunk(projects, chunk) {
			args := make([]any, 0, len(ids)+1)
			for _, id := range ids {
				args = append(args, id)
			}
			out = append(out, stmt{
				query: "ALTER TABLE " + table + " DELETE WHERE project_id IN (" + strings.Repeat("?, ", len(ids)-1) +
					"?) AND bucket < toDateTime(?, 'UTC') SETTINGS mutations_sync = 0",
				args: append(args, bound),
			})
		}
	}
	return out
}

// deleteBelow queues from table the delete of each project's rows below its
// bound, and logs each project's.
func (r *Rollup) deleteBelow(ctx context.Context, db querier, table string, bounds map[string]time.Time) error {
	for _, s := range deleteStatements(table, bounds, deleteChunk) {
		if _, err := db.ExecContext(ctx, s.query, s.args...); err != nil {
			return fmt.Errorf("delete from %s: %w", table, err)
		}
	}
	for _, project := range slices.Sorted(maps.Keys(bounds)) {
		slog.InfoContext(ctx, "rebuilding "+r.label+": queued the delete from "+table+
			" of a project's rows that purge or retention deleted from the live table during the rebuild",
			slog.String("project_id", project), slog.Time("before", bounds[project]))
	}
	return nil
}

// mutation is one of a table's unfinished mutations, as system.mutations lists
// it.
type mutation struct {
	id, command, reason string
	partsToDo           int64
}

// String names m for an error: its id, its command cut short, and why it
// fails, if it does.
func (m mutation) String() string {
	command := m.command
	if r := []rune(command); len(r) > 200 {
		command = string(r[:200]) + "..."
	}
	s := "mutation " + m.id + ", " + command
	if m.reason != "" {
		s += ", failing with: " + m.reason
	}
	return s
}

// failing returns ErrMutationFailing for m, on table.
func (m mutation) failing(table string) error {
	return fmt.Errorf("%s: %w: %s; ClickHouse retries it, so fix its cause, or drop it with KILL MUTATION WHERE database = currentDatabase() AND table = '%s' AND mutation_id = '%s', and rerun",
		table, ErrMutationFailing, m, table, m.id)
}

// unfinishedMutation returns table's unfinished mutation, a failing one first,
// else the oldest, or nil for none. A killed one counts as finished, since
// ClickHouse is dropping it.
func unfinishedMutation(ctx context.Context, db querier, table string) (*mutation, error) {
	var m mutation
	err := db.QueryRowContext(ctx, "SELECT mutation_id, command, latest_fail_reason, parts_to_do FROM system.mutations"+
		" WHERE database = currentDatabase() AND table = ? AND NOT is_done AND NOT is_killed"+
		" ORDER BY latest_fail_reason = '', create_time LIMIT 1"+plainRead, table).Scan(&m.id, &m.command, &m.reason, &m.partsToDo)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read %s's mutations: %w", table, err)
	}
	return &m, nil
}

// refuseFailing returns ErrMutationFailing for table's failing mutation, if it
// has one: a rebuild would otherwise wait on it, after its whole backfill.
func refuseFailing(ctx context.Context, db querier, table string) error {
	m, err := unfinishedMutation(ctx, db, table)
	if err != nil || m == nil || m.reason == "" {
		return err
	}
	return m.failing(table)
}

// mutationPoll is how often waitMutations reads a table's mutations.
const mutationPoll = time.Second

// waitMutations returns once table has no unfinished mutation. It returns
// ErrMutationFailing at once for a failing one, and ErrMutationsUnfinished once
// deleteWait has passed, each naming the mutation. It bounds itself with a
// timer, not a deadline on ctx, which clickhouse-go would send on as
// max_execution_time.
func waitMutations(ctx context.Context, db querier, table string) error {
	until := time.Now().Add(deleteWait)
	for {
		m, err := unfinishedMutation(ctx, db, table)
		switch {
		case err != nil:
			return err
		case m == nil:
			return nil
		case m.reason != "":
			return m.failing(table)
		case !time.Now().Before(until):
			return fmt.Errorf("%s: %w in %s: %s, with %d parts to do; rerun once it finishes",
				table, ErrMutationsUnfinished, deleteWait, m, m.partsToDo)
		}
		timer := time.NewTimer(mutationPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// floorCopy deletes from the copy the rows that purge and retention deleted
// from the live table since f0, its floors once the backfill began, and that
// events no longer holds (lowerToEvents), and returns the live table's floors
// once its deletes finished (f1). It waits for those deletes first, and once
// it queued its own, for them, so readers of the copy swapped in never see
// their rows.
func (r *Rollup) floorCopy(ctx context.Context, db querier, next into, f0 floors, cutover time.Time, s settings) (floors, error) {
	if err := waitMutations(ctx, db, r.table); err != nil {
		return nil, err
	}
	f1, err := readFloors(ctx, db, r.table)
	if err != nil {
		return nil, err
	}
	bounds := risen(f0, f1, bucketOf(cutover))
	if len(bounds) == 0 {
		return f1, nil
	}
	if bounds, err = lowerToEvents(ctx, db, next.table, bounds); err != nil {
		return nil, err
	}
	if err := s.held(ctx); err != nil {
		return nil, err
	}
	if err := r.deleteBelow(ctx, db, next.table, bounds); err != nil {
		return nil, err
	}
	return f1, waitMutations(ctx, db, next.table)
}

// catchUp deletes from the live table, the copy once swapped in, the rows that
// purge and retention deleted from the old table since f1, and that events no
// longer holds (lowerToEvents). It drops the copy's
// view first, which writes into the old table since the exchange, then waits
// for the old table's deletes, which followed its rows through the exchange,
// and reads its floors. It queues its deletes without waiting for them: on the
// live table, they are purge's and retention's to see from then on.
func (r *Rollup) catchUp(ctx context.Context, db querier, next into, f1 floors, cutover time.Time, s settings) error {
	if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+next.view); err != nil {
		return fmt.Errorf("drop %s: %w", next.view, err)
	}
	if err := waitMutations(ctx, db, next.table); err != nil {
		return err
	}
	f2, err := readFloors(ctx, db, next.table)
	if err != nil {
		return err
	}
	bounds := risen(f1, f2, bucketOf(cutover))
	if len(bounds) == 0 {
		return nil
	}
	if bounds, err = lowerToEvents(ctx, db, r.table, bounds); err != nil {
		return err
	}
	if err := s.held(ctx); err != nil {
		return err
	}
	return r.deleteBelow(ctx, db, r.table, bounds)
}
