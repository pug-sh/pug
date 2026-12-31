// Package rollup30m builds the 30-minute UTC event rollup: the materialized view
// that fills dashboard_event_rollup_30m (migration 018) from events, and the
// backfill of every event stamped before the view existed. Migration 019 builds
// it on upgrade, and `pug clickhouse rebuild-rollup` rebuilds it on demand.
//
// It runs on a *sql.DB, the handle goose gives a Go migration, and doesn't import
// insights, whose own tests import the test harness, which runs migration 019.
package rollup30m

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// Table is the rollup, which migration 018 creates empty.
	Table = "dashboard_event_rollup_30m"
	// View is the materialized view that fills Table from events. A build creates
	// it as buildingView and gives it this name as its last step, so View exists
	// only once a build has finished. Built, migration 019 and the server's
	// startup check all key on it, and none of them takes an interrupted build for
	// a finished one.
	View         = "dashboard_event_rollup_30m_mv"
	buildingView = "dashboard_event_rollup_30m_mv_building"
)

// BuiltQuery counts View in the connection's database: 1 once a build has
// finished, 0 before one has and while one runs. Built runs it here, and the
// server runs it on its own connection at start.
func BuiltQuery() *chq.Query {
	return chq.NewQuery().
		Select("count()").
		From("system.tables").
		Where(chq.RawCond("database = currentDatabase()"), chq.Eq("name", View))
}

// BuildIDQuery returns View's UUID in the connection's database, or "" before a
// build has finished and while one runs. A build drops View before it empties
// Table, and creates another, with a UUID of its own. So a reader that gets the
// same UUID before and after its reads knows that no build emptied Table between.
func BuildIDQuery() *chq.Query {
	return chq.NewQuery().
		Select("any(toString(uuid))").
		From("system.tables").
		Where(chq.RawCond("database = currentDatabase()"), chq.Eq("name", View))
}

const (
	// defaultLead is the time from a build reading ClickHouse's clock to its
	// cutover. It only has to cover creating the view. An insert stamps its rows
	// and picks the views it writes to in the same moment: when it starts, or for
	// an async insert when ClickHouse flushes its buffer. So once the view exists
	// before the cutover, an insert that began without it carries an insert_time
	// before the cutover, and the backfill counts it; one stamped at or after the
	// cutover began after the view existed, and the view counts it. A build checks
	// that, and starts over when the view came too late. ClickHouse stamps
	// insert_time, so its clock places the cutover and ends the wait, and no other
	// clock's offset counts against the lead.
	defaultLead = 30 * time.Second
	// defaultSettle is how far past the cutover, by ClickHouse's clock, a build
	// waits before it backfills, so an insert stamped before the cutover but still
	// running at it, such as a large batch or an async insert's flush, has
	// committed by then.
	defaultSettle = 2 * time.Minute
	// DefaultMaxMemory caps each month's backfill INSERT.
	DefaultMaxMemory uint64 = 4 << 30
	// monthTimeout is how long each month's backfill INSERT may take.
	monthTimeout = 6 * time.Hour
)

// ErrInUse refuses a build without Truncate over a rollup that holds rows or has
// a view: a finished build that servers may be reading, or a build still running.
var ErrInUse = errors.New("the 30-minute rollup is built or being built")

// ErrCutoverPassed fails a build whose view came to exist after its cutover on
// every attempt: ClickHouse took longer than the lead to create it.
var ErrCutoverPassed = errors.New("the 30-minute rollup's view was created after its cutover")

// Columns is Table's column list, in Select's order.
const Columns = "project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state"

// selectColumns are Select's expressions, with dim_name and dim_value read
// from name and value.
func selectColumns(name, value string) string {
	return `project_id,
    toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket,
    kind,
    ` + name + ` AS dim_name,
    ` + value + ` AS dim_value,
    toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless,
    toUInt8(bot) AS bot,
    count() AS cnt,
    uniqState(distinct_id) AS uniq_state`
}

// dims are Select's dimensions, each with the value it takes from events, in
// Select's order; TestDimColumnsMatchSelect pins them to it.
var dims = []struct{ name, value string }{
	{"$__total__", "''"},
	{"$country", "coalesce(country, '')"},
	{"$region", "coalesce(region, '')"},
	{"$city", "coalesce(city, '')"},
	{"$os", "coalesce(os, '')"},
	{"$browser", "coalesce(browser, '')"},
	{"$device", "coalesce(device, '')"},
	{"$platform", "coalesce(platform, '')"},
	{"$utmSource", "coalesce(utm_source, '')"},
	{"$utmMedium", "coalesce(utm_medium, '')"},
	{"$utmCampaign", "coalesce(utm_campaign, '')"},
	{"$pathname", "coalesce(pathname, '')"},
	{"$hostname", "coalesce(hostname, '')"},
	{"$referrerDomain", "coalesce(referrer_domain, '')"},
	{"$channel", "coalesce(channel, '')"},
	{"$locale", "coalesce(locale, '')"},
	{"$screenSize", "coalesce(screen_size, '')"},
	{"$utmTerm", "coalesce(utm_term, '')"},
	{"$utmContent", "coalesce(utm_content, '')"},
	{"$browserVersion", "coalesce(browser_version, '')"},
	{"$osVersion", "coalesce(os_version, '')"},
}

// Dims yields Select's dimensions in its order: the name of each, and the value it takes from events.
func Dims() iter.Seq2[string, string] {
	return func(yield func(name, value string) bool) {
		for _, d := range dims {
			if !yield(d.name, d.value) {
				return
			}
		}
	}
}

// DimColumns returns Select's expressions for one dimension, over events with
// no ARRAY JOIN, and false for a name the rollup doesn't hold. Insights reads a
// window's partial buckets through them, so those rows equal the view's.
// (ClickHouse 26.5's analyzer loses an ARRAY JOIN's columns when a query tests
// them with IN over a CTE, which a breakdown's top N does.)
func DimColumns(name string) (string, bool) {
	for _, d := range dims {
		if d.name == name {
			return selectColumns("'"+d.name+"'", d.value), true
		}
	}
	return "", false
}

// DimTuples is Select's array of an event's dimensions, a (name, value) tuple each. Insights
// joins events with it to count the events no rollup serves by every dimension at once.
func DimTuples() string {
	tuples := make([]string, len(dims))
	for i, d := range dims {
		tuples[i] = "('" + d.name + "', " + d.value + ")"
	}
	return "[" + strings.Join(tuples, ", ") + "]"
}

// Select is what the view runs over events, before its WHERE and GROUP BY: one
// row per event and dimension, bucketed on a 30-minute UTC grid. The backfill
// reads the same columns and dimensions with FINAL. The dimensions are the daily
// rollup's; insights' TestRollup30mDimsMatchDailyMV pins them to migration 012's,
// tuple for tuple, and TestDimColumnsMatchSelect pins dims to them.
const Select = selectRows + "\nFROM events\n" + joinDims // puglint:exempt (part of a CREATE, and the builder only writes SELECTs)

const selectRows = `SELECT
    project_id,
    toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket,
    kind,
    dim.1 AS dim_name,
    dim.2 AS dim_value,
    toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless,
    toUInt8(bot) AS bot,
    count() AS cnt,
    uniqState(distinct_id) AS uniq_state`

const joinDims = `ARRAY JOIN [
    ('$__total__', ''),
    ('$country', coalesce(country, '')),
    ('$region', coalesce(region, '')),
    ('$city', coalesce(city, '')),
    ('$os', coalesce(os, '')),
    ('$browser', coalesce(browser, '')),
    ('$device', coalesce(device, '')),
    ('$platform', coalesce(platform, '')),
    ('$utmSource', coalesce(utm_source, '')),
    ('$utmMedium', coalesce(utm_medium, '')),
    ('$utmCampaign', coalesce(utm_campaign, '')),
    ('$pathname', coalesce(pathname, '')),
    ('$hostname', coalesce(hostname, '')),
    ('$referrerDomain', coalesce(referrer_domain, '')),
    ('$channel', coalesce(channel, '')),
    ('$locale', coalesce(locale, '')),
    ('$screenSize', coalesce(screen_size, '')),
    ('$utmTerm', coalesce(utm_term, '')),
    ('$utmContent', coalesce(utm_content, '')),
    ('$browserVersion', coalesce(browser_version, '')),
    ('$osVersion', coalesce(os_version, ''))
] AS dim`

// Keys are the columns Select groups by: every column but the aggregates.
const Keys = "project_id, bucket, kind, dim_name, dim_value, cookieless, bot"

const groupBy = "GROUP BY " + Keys

// Options configures Build. The zero value builds with the defaults.
type Options struct {
	// Truncate lets a build replace a rollup that holds rows or has a view.
	Truncate bool
	// MaxMemoryUsage caps each month's INSERT; 0 means DefaultMaxMemory.
	MaxMemoryUsage uint64
	// Lead and Settle default to 30 seconds and 2 minutes; tests shorten them.
	Lead, Settle time.Duration
	// Wait, when set, replaces waiting until ClickHouse's clock reaches until, the
	// cutover plus Settle. Tests write rows on both sides of the cutover in it.
	Wait func(ctx context.Context, until time.Time) error
}

// Build fills the rollup from scratch. It drops any view and empties the table.
// Over an events table with no rows and no insert running, as system.processes
// shows, it creates a view that takes every row, and has nothing to backfill.
// Otherwise the view takes the rows whose insert_time is at or after a cutover
// that ClickHouse's clock sets; once that clock has passed the cutover by the
// settle, Build inserts every row stamped before it, one UTC month of
// occur_time at a time. Either way each event is counted once, on whichever
// side of the cutover ClickHouse stamped it. Build ends by renaming the view to
// View.
//
// A build that fails or is cut off leaves no View, so Built stays false, and the
// next build, with Truncate, starts over. Two builds must not run at once: each
// would empty the table under the other.
func Build(ctx context.Context, db *sql.DB, opts Options) error {
	if !opts.Truncate {
		if err := refuseInUse(ctx, db); err != nil {
			return err
		}
	}
	if err := Drop(ctx, db); err != nil {
		return err
	}

	empty, err := eventsEmpty(ctx, db)
	if err != nil {
		return err
	}
	if empty {
		// Nothing to backfill, so the view can take every row from its creation.
		// It misses only the rows of inserts that picked their views before it
		// existed (see defaultLead). Each runs as a query until it has committed:
		// an INSERT, or the flush of an async one, which runs on its own once the
		// insert is queued. A queued insert whose flush has not begun picks the
		// view when it does. So once none runs here, every row the view missed
		// is in events, and an events table still empty holds none. Otherwise a
		// cutover's backfill counts them.
		if err := createView(ctx, db, ""); err != nil {
			return err
		}
		running, err := insertsRunning(ctx, db)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			// Reading system.processes takes a grant that nothing else here
			// needs, and a cutover needs no such check.
			slog.WarnContext(ctx, "can't tell whether events are being written; building the 30-minute rollup with a cutover",
				slogx.Error(err))
		} else {
			if !running {
				if empty, err = eventsEmpty(ctx, db); err != nil {
					return err
				}
				if empty {
					return finish(ctx, db)
				}
			}
			slog.InfoContext(ctx, "events are being written; building the 30-minute rollup with a cutover")
		}
		if err := Drop(ctx, db); err != nil {
			return err
		}
	}
	return buildWithCutover(ctx, db, opts)
}

// refuseInUse returns ErrInUse while the rollup holds rows or has a view.
func refuseInUse(ctx context.Context, db *sql.DB) error {
	rows, err := count(ctx, db, chq.NewQuery().Select("count()").From(Table)) // puglint:exempt (any project's rows count)
	if err != nil {
		return fmt.Errorf("count %s: %w", Table, err)
	}
	views, err := count(ctx, db, chq.NewQuery().
		Select("count()").
		From("system.tables").
		Where(chq.RawCond("database = currentDatabase()"), chq.In("name", []string{View, buildingView})))
	if err != nil {
		return fmt.Errorf("look up %s: %w", View, err)
	}
	if rows > 0 || views > 0 {
		return fmt.Errorf("%w (%d rows): turn PUG_ROLLUP_30M_ENABLED off on every server and on `pug cron tiles` and `pug cron weekly`, make sure no other build runs, then rebuild with truncate",
			ErrInUse, rows)
	}
	return nil
}

// buildWithCutover splits events on a cutover: the view takes the rows stamped
// at or after it, and the backfill the rows stamped before it.
func buildWithCutover(ctx context.Context, db *sql.DB, opts Options) error {
	lead, settle := opts.Lead, opts.Settle
	if lead == 0 {
		lead = defaultLead
	}
	if settle == 0 {
		settle = defaultSettle
	}
	maxMemory := opts.MaxMemoryUsage
	if maxMemory == 0 {
		maxMemory = DefaultMaxMemory
	}
	wait := opts.Wait
	if wait == nil {
		wait = func(ctx context.Context, until time.Time) error { return waitForClickHouse(ctx, db, until) }
	}

	cutover, err := createViewBeforeCutover(ctx, db, lead)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "created the 30-minute rollup's view; the backfill starts once ClickHouse's clock passes the cutover by the settle",
		slog.Time("cutover", cutover), slog.Duration("settle", settle))

	if err := wait(ctx, cutover.Add(settle)); err != nil {
		return fmt.Errorf("wait for the cutover: %w", err)
	}

	months, err := backfillMonths(ctx, db, cutover)
	if err != nil {
		return err
	}
	for _, from := range months {
		start := time.Now()
		if err := backfill(ctx, db, cutover, from, maxMemory); err != nil {
			return fmt.Errorf("backfill %s: %w", from.Format("2006-01"), err)
		}
		slog.InfoContext(ctx, "backfilled a month of the 30-minute rollup",
			slog.String("month", from.Format("2006-01")), slog.Duration("took", time.Since(start).Round(time.Millisecond)))
	}
	return finish(ctx, db)
}

// backfill inserts the month that starts at from, and sends its INSERT once. A
// *sql.DB sends a statement again when its connection breaks, or when the driver
// gives up on the answer, after five minutes unless there is a deadline. But
// ClickHouse keeps what the first one wrote, so the month would count twice.
func backfill(ctx context.Context, db *sql.DB, cutover, from time.Time, maxMemory uint64) error {
	ctx, cancel := context.WithTimeout(ctx, monthTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, backfillQuery, cutover, from, from.AddDate(0, 1, 0), maxMemory)
	return err
}

// viewAttempts is how many cutovers a build tries before it gives up on creating
// its view ahead of one.
const viewAttempts = 3

// createViewBeforeCutover creates the view with a cutover the lead past
// ClickHouse's clock, and returns the cutover once the view exists ahead of it.
// It reads the clock again after creating the view. If that clock has passed the
// cutover, an insert that began between the two carries an insert_time at or
// after the cutover but never writes to the view, so neither the view nor the
// backfill would count it: the build drops the view and tries a new cutover.
func createViewBeforeCutover(ctx context.Context, db *sql.DB, lead time.Duration) (time.Time, error) {
	for attempt := 1; ; attempt++ {
		now, err := clickHouseNow(ctx, db)
		if err != nil {
			return time.Time{}, err
		}
		cutover := ceilSecond(now.Add(lead))
		if err := createView(ctx, db, "WHERE insert_time >= "+utcDateTime64(cutover)); err != nil {
			return time.Time{}, err
		}
		created, err := clickHouseNow(ctx, db)
		if err != nil {
			return time.Time{}, err
		}
		if created.Before(cutover) {
			return cutover, nil
		}
		if attempt == viewAttempts {
			return time.Time{}, fmt.Errorf("%w %d times running: ClickHouse took longer than the %s lead to create %s",
				ErrCutoverPassed, viewAttempts, lead, buildingView)
		}
		slog.WarnContext(ctx, "ClickHouse's clock passed the cutover before the 30-minute rollup's view existed; trying a new cutover",
			slog.Time("cutover", cutover), slog.Time("clock", created))
		// The view may hold rows stamped from the cutover on, which the next
		// cutover's backfill counts: Drop empties the table with it.
		if err := Drop(ctx, db); err != nil {
			return time.Time{}, err
		}
	}
}

// Built reports whether a build has finished: whether View exists.
func Built(ctx context.Context, db *sql.DB) (bool, error) {
	n, err := count(ctx, db, BuiltQuery())
	if err != nil {
		return false, fmt.Errorf("look up %s: %w", View, err)
	}
	return n > 0, nil
}

// count runs a query of one row that holds a count.
func count(ctx context.Context, db *sql.DB, q *chq.Query) (uint64, error) {
	query, args, err := q.Build()
	if err != nil {
		return 0, err
	}
	var n uint64
	err = db.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// Drop removes both views and empties the table, leaving the rollup as migration
// 018 created it. Build starts with it, and migration 019's down step is it.
func Drop(ctx context.Context, db *sql.DB) error {
	for _, v := range []string{View, buildingView} {
		if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+v+" SYNC"); err != nil {
			return fmt.Errorf("drop %s: %w", v, err)
		}
	}
	if _, err := db.ExecContext(ctx, "TRUNCATE TABLE "+Table+" SYNC"); err != nil {
		return fmt.Errorf("truncate %s: %w", Table, err)
	}
	return nil
}

// createView creates the view under its building name, with where between its
// SELECT and GROUP BY.
func createView(ctx context.Context, db *sql.DB, where string) error {
	query := "CREATE MATERIALIZED VIEW " + buildingView + " TO " + Table + " AS\n" + Select + "\n"
	if where != "" {
		query += where + "\n"
	}
	if _, err := db.ExecContext(ctx, query+groupBy); err != nil {
		return fmt.Errorf("create %s: %w", buildingView, err)
	}
	return nil
}

// finish gives the view its own name, which marks the build finished.
func finish(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "RENAME TABLE "+buildingView+" TO "+View); err != nil {
		return fmt.Errorf("rename %s to %s: %w", buildingView, View, err)
	}
	slog.InfoContext(ctx, "built the 30-minute rollup")
	return nil
}

// eventsEmpty reports whether events holds no row, reading at most one.
func eventsEmpty(ctx context.Context, db *sql.DB) (bool, error) {
	n, err := count(ctx, db, chq.NewQuery().
		With("event", chq.NewQuery().Select("1").From("events").Limit(1)). // puglint:exempt (any project's event counts)
		Select("count()").
		From("event"))
	if err != nil {
		return false, fmt.Errorf("look for events: %w", err)
	}
	return n == 0, nil
}

// insertsRunning reports whether system.processes lists an insert into this
// database that has begun and not yet committed: an INSERT query or an async
// insert's flush, run in this database or naming it. A flush runs in the
// server's default database, and its query names the table it writes. A query
// that holds the name for another reason costs only a cutover.
func insertsRunning(ctx context.Context, db *sql.DB) (bool, error) {
	n, err := count(ctx, db, chq.NewQuery().
		Select("count()").
		From("system.processes").
		Where(
			chq.In("query_kind", []string{"Insert", "AsyncInsertFlush"}),
			chq.RawCond("(current_database = currentDatabase() OR position(query, currentDatabase()) > 0)"),
		))
	if err != nil {
		return false, fmt.Errorf("look for running inserts: %w", err)
	}
	return n > 0, nil
}

// backfillQuery inserts the events of one UTC month of occur_time stamped before
// the cutover; its arguments are the cutover, the month's first instant, the
// next month's and max_memory_usage.
//
// FINAL counts an event that was sent twice once, as its newest copy has it, even
// while events holds both copies. It drops the older copies before the WHERE reads
// insert_time, so an event sent again after the cutover is left to the view, which
// counts that copy. An event's copies share its minute, and so its partition, so
// FINAL merges each partition on its own. Without that setting it would read every
// partition for each month.
//
// The bounds compare as DateTime64, because ClickHouse prunes parts by a
// whole-second toDateTime bound on occur_time as if it were a second earlier: a
// part whose rows all sit in a month's last second would fall out of both months.
const backfillQuery = "INSERT INTO " + Table + " (" + Columns + ")\n" + selectRows + "\nFROM events FINAL\n" + joinDims +
	"\nWHERE insert_time < toDateTime64(?, 3, 'UTC')" +
	" AND occur_time >= toDateTime64(?, 3, 'UTC') AND occur_time < toDateTime64(?, 3, 'UTC')\n" +
	groupBy + "\nSETTINGS max_memory_usage = ?, do_not_merge_across_partitions_select_final = 1"

// backfillMonths lists the UTC months of occur_time among rows stamped before
// the cutover, oldest first.
func backfillMonths(ctx context.Context, db *sql.DB, cutover time.Time) ([]time.Time, error) {
	query, args, err := chq.NewQuery().
		Select("DISTINCT toYYYYMM(occur_time, 'UTC') AS m").
		From("events"). // puglint:exempt (the rollup is built from every project's events)
		Where(chq.Lt("insert_time", cutover)).
		OrderBy("m").
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the months query: %w", err)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list months: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var months []time.Time
	for rows.Next() {
		var m uint32
		if err := rows.Scan(&m); err != nil {
			return nil, fmt.Errorf("scan month: %w", err)
		}
		months = append(months, time.Date(int(m/100), time.Month(m%100), 1, 0, 0, 0, 0, time.UTC))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list months: %w", err)
	}
	return months, nil
}

// clickHouseNow reads ClickHouse's clock, the one that stamps insert_time.
func clickHouseNow(ctx context.Context, db *sql.DB) (time.Time, error) {
	var ms int64
	if err := db.QueryRowContext(ctx, "SELECT toUnixTimestamp64Milli(now64(3))").Scan(&ms); err != nil {
		return time.Time{}, fmt.Errorf("read ClickHouse's clock: %w", err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

// waitForClickHouse returns once ClickHouse's clock has reached until. It sleeps
// for what that clock says is left and reads it again, so this host's clock
// never decides when the wait ends.
func waitForClickHouse(ctx context.Context, db *sql.DB, until time.Time) error {
	for {
		now, err := clickHouseNow(ctx, db)
		if err != nil {
			return err
		}
		left := until.Sub(now)
		if left <= 0 {
			return nil
		}
		timer := time.NewTimer(left)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ceilSecond rounds t up to a whole second, the precision of the literal the
// cutover is written into.
func ceilSecond(t time.Time) time.Time {
	if s := t.Truncate(time.Second); !s.Equal(t) {
		return s.Add(time.Second)
	}
	return t
}

// utcDateTime64 renders t as a ClickHouse UTC instant literal.
func utcDateTime64(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format("2006-01-02 15:04:05") + "', 3, 'UTC')"
}
