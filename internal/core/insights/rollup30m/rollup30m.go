// Package rollup30m builds the 30-minute UTC rollups: for each, the materialized
// view that fills its table from events, and the backfill of every event stamped
// before the view existed. A Rollup describes one. Events is the event rollup,
// which migration 018 creates and migration 019 builds on upgrade, and
// `pug clickhouse rebuild-rollup` rebuilds it on demand. Numeric is the numeric
// property rollup, which migrations 021 and 022 create and build.
//
// It runs on a *sql.DB, the handle goose gives a Go migration, each run on one
// of its connections (querier), and imports no package that imports the test
// harness, so the harness can run the migrations without importing insights,
// whose own tests import the harness.
package rollup30m

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/pug-sh/pug/internal/slogx"
)

// Table is the event rollup, which migration 018 creates empty.
const Table = "dashboard_event_rollup_30m"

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
	// committed by then. The events worker, the one writer of a live
	// deployment, runs each batch under a 20-second ProcessingTimeout, which
	// cancels the insert on ClickHouse well inside the settle. The demo worker
	// and pug seed set no deadline: a batch of theirs stalled past the settle
	// would miss the backfill, on a demo or local database only.
	defaultSettle = 2 * time.Minute
	// DefaultMaxMemory caps each month's backfill INSERT.
	DefaultMaxMemory uint64 = 4 << 30
	// DefaultMaxExecutionTime bounds each month's backfill INSERT, far past what
	// a month should take: it is there to end one that hangs.
	DefaultMaxExecutionTime = time.Hour
)

// ErrInUse refuses a build without Truncate over a rollup that holds rows or has
// a view: a finished build that servers may be reading, or an unfinished one. A
// build still running holds the lock, which refuses first (ErrBuildRunning).
var ErrInUse = errors.New("built or being built")

// ErrNotNative refuses a run not known to reach ClickHouse over its native
// protocol: over HTTP, a restart of ClickHouse doesn't stop a run that outlived
// its lock (querier).
var ErrNotNative = errors.New("needs ClickHouse's native protocol")

// ErrCutoverPassed fails a build whose view came to exist after its cutover on
// every attempt: ClickHouse took longer than the lead to create it.
var ErrCutoverPassed = errors.New("view was created after its cutover")

// Columns is Table's column list, in Select's order.
const Columns = "project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state"

// bucketSQL is an event's 30-minute UTC bucket, which both rollups key on.
const bucketSQL = "toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC')"

// selectColumns are Select's expressions, with dim_name and dim_value read
// from name and value.
func selectColumns(name, value string) string {
	return `project_id,
    ` + bucketSQL + ` AS bucket,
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

// Select is what the view and the backfill both run over events, before their
// WHERE and GROUP BY: one row per event and dimension, bucketed on a 30-minute
// UTC grid. The dimensions are the daily rollup's; insights'
// TestRollup30mDimsMatchDailyMV pins them to migration 012's, tuple for tuple,
// and TestDimColumnsMatchSelect pins dims to them.
const Select = `SELECT
    project_id,
    toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket,
    kind,
    dim.1 AS dim_name,
    dim.2 AS dim_value,
    toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless,
    toUInt8(bot) AS bot,
    count() AS cnt,
    uniqState(distinct_id) AS uniq_state
FROM events
ARRAY JOIN [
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

// Column is one of a rollup table's columns, named and typed as system.columns
// gives them.
type Column struct{ Name, Type string }

// Rollup is one 30-minute rollup: its table, the view that fills the table from
// events, and the SELECT that the view and a backfill both run.
type Rollup struct {
	// label names the rollup in logs and errors.
	label string
	// flag is its --rollup value on pug clickhouse rebuild-rollup.
	flag string
	// table is the rollup's table; its view is table + "_mv".
	table string
	// columns are the table's columns, in selectSQL's order.
	columns []Column
	// selectSQL is what the view and a backfill run over events, before their
	// WHERE and GROUP BY.
	selectSQL string
	// keys are the columns selectSQL groups by.
	keys string
}

// Events is the 30-minute event rollup: a count and a uniq state per project,
// bucket, kind, dimension and value.
var Events = &Rollup{
	label: "the 30-minute event rollup",
	flag:  "events",
	table: Table,
	columns: []Column{
		{Name: "project_id", Type: "String"},
		{Name: "bucket", Type: "DateTime('UTC')"},
		{Name: "kind", Type: "LowCardinality(String)"},
		{Name: "dim_name", Type: "LowCardinality(String)"},
		{Name: "dim_value", Type: "String"},
		{Name: "cookieless", Type: "UInt8"},
		{Name: "bot", Type: "UInt8"},
		{Name: "cnt", Type: "SimpleAggregateFunction(sum, UInt64)"},
		{Name: "uniq_state", Type: "AggregateFunction(uniq, String)"},
	},
	selectSQL: Select,
	keys:      Keys,
}

// Table returns the rollup's table.
func (r *Rollup) Table() string { return r.table }

// View returns the view that fills the table, which exists only once a build
// has finished.
func (r *Rollup) View() string { return r.table + "_mv" }

// TableColumns returns the table's columns, in the order the view selects them.
func (r *Rollup) TableColumns() []Column { return slices.Clone(r.columns) }

// BuiltQuery counts the rollup's view in the connection's database: 1 once a
// build has finished, 0 before one has and while one runs. Built runs it, and
// the server runs it on its own connection at start.
func (r *Rollup) BuiltQuery() string {
	return "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = '" + r.View() + "'"
}

// buildingView is the name a build creates the view under, until it finishes.
func (r *Rollup) buildingView() string { return r.table + "_mv_building" }

// columnList is the table's column names, comma-separated, in selectSQL's order.
func (r *Rollup) columnList() string {
	names := make([]string, len(r.columns))
	for i, c := range r.columns {
		names[i] = c.Name
	}
	return strings.Join(names, ", ")
}

// viewQuery is the view's query: selectSQL, then where when given, then the
// GROUP BY.
func (r *Rollup) viewQuery(where string) string {
	q := r.selectSQL + "\n"
	if where != "" {
		q += where + "\n"
	}
	return q + "GROUP BY " + r.keys
}

// into names where a build writes: a table, and the view that fills it.
type into struct{ table, view string }

// Options configures Build. The zero value builds with the defaults.
type Options struct {
	// Truncate lets a build replace a rollup that holds rows or has a view.
	// Rebuild refuses it.
	Truncate bool
	// MaxMemoryUsage caps each month's INSERT; 0 means DefaultMaxMemory.
	MaxMemoryUsage uint64
	// MaxExecutionTime bounds each month's INSERT; 0 means
	// DefaultMaxExecutionTime. Build and Rebuild refuse a negative one.
	MaxExecutionTime time.Duration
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
// the rollup's view name.
//
// A build that fails or is cut off before that rename leaves no finished view,
// so Built stays false, and the next build, with Truncate, starts over. One that
// loses ClickHouse's answer to the rename may have finished, and says so: Built
// tells. One that fails only to drop its lock once finished says so too: its
// view serves, and only the lock stays, refusing later runs until dropped by
// hand. A build first takes
// the rollup's lock, and refuses with ErrBuildRunning while another build or
// rebuild holds it: each would empty or fill a table under the other. It takes
// over a lock a restart of ClickHouse emptied, and stops with ErrLockLost
// before its next change once its own no longer names it (runLock). It stops
// too where its connection breaks (querier).
func (r *Rollup) Build(ctx context.Context, db *sql.DB, opts Options) error {
	if err := opts.check(r.label); err != nil {
		return err
	}
	return r.run(ctx, db, "build", func(ctx context.Context, c *sql.Conn, l *runLock) error {
		s, err := r.settings(ctx, c, l, opts, false)
		if err != nil {
			return err
		}
		return r.build(ctx, c, opts.Truncate, s)
	})
}

// querier is what a run's statements go through: a *sql.Conn, one connection
// held for the whole run. database/sql's DB retries a statement whose
// connection answers driver.ErrBadConn on another connection, and clickhouse-go
// answers that when the connection breaks after the statement went out too,
// once the server may have run it: a month's INSERT would add its rows twice,
// and an EXCHANGE TABLES swap the old table back in. A *sql.Conn retries
// nothing, and closes once its connection breaks, so a run stops where that
// happens. On the native protocol, a restart of ClickHouse, the one thing that
// empties a run's lock, breaks the connection, so a run cut off by one sends
// nothing after it, though another run may have taken its lock over. Over HTTP
// each statement is a request of its own, which a restart breaks nothing of, so
// a run refuses a connection over HTTP (requireNative).
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// withoutDeadline returns a run's context: ctx, done when ctx is, with ctx's
// deadline hidden. clickhouse-go sends a context's deadline on every statement
// as max_execution_time, the time left plus 5 seconds, which a profile that
// caps max_execution_time refuses past its cap, and one that fixes it refuses
// always. ctx's deadline still stops every statement, through Done, as its
// cancel does, and Err and context.Cause still report it. Each month's INSERT
// runs under a deadline of its own (backfillMonth).
func withoutDeadline(ctx context.Context) context.Context { return noDeadline{ctx} }

// noDeadline is a context with its deadline hidden (withoutDeadline).
type noDeadline struct{ context.Context }

// Deadline reports none.
func (noDeadline) Deadline() (time.Time, bool) { return time.Time{}, false }

// run runs f, the run named what, under the rollup's lock, on one connection
// of db (querier), which must speak the native protocol (requireNative): it takes
// the lock, runs f and drops the lock. The release goes through db's pool
// instead, once the run has handed its connection back: one that broke can't
// drop the lock, which would refuse every later run until someone dropped it by
// hand. It runs even when taking the lock failed, as one whose reply was lost
// does once the lock exists, and drops only a lock that names this run. A
// release that fails after f finished says f finished. The run, f included,
// goes under ctx with its deadline hidden (withoutDeadline).
func (r *Rollup) run(ctx context.Context, db *sql.DB, what string, f func(ctx context.Context, c *sql.Conn, l *runLock) error) (err error) {
	ctx = withoutDeadline(ctx)
	c, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect for %s: %w", r.label, err)
	}
	var l *runLock
	defer func() {
		_ = c.Close()
		if l == nil {
			// Refused before it tried to take the lock.
			return
		}
		rerr := l.release(ctx)
		if rerr != nil && err == nil {
			rerr = fmt.Errorf("%s: the %s finished, but its lock stayed: %w", r.label, what, rerr)
		}
		err = errors.Join(err, rerr)
	}()
	if err := r.requireNative(ctx, c, what); err != nil {
		return err
	}
	if l, err = r.newLock(ctx, c, db); err != nil {
		return err
	}
	if err := l.take(ctx); err != nil {
		return err
	}
	if err := afterTake(); err != nil {
		return err
	}
	return f(ctx, c, l)
}

// requireNative returns ErrNotNative unless the run is known to reach ClickHouse
// over the native protocol. A run relies on its one connection breaking at a
// restart of ClickHouse, which stops it before another run can take its lock
// over (querier). Over HTTP each statement is a request of its own, and a
// restart between two would go unnoticed.
func (r *Rollup) requireNative(ctx context.Context, db querier, what string) error {
	native, err := overNative(ctx, db)
	if err != nil {
		return fmt.Errorf("%s: %w, and the %s can't tell whether it has it (%w): GRANT SELECT ON system.processes to the user that runs it, or set allow_get_client_http_header = 1 for that user",
			r.label, ErrNotNative, what, err)
	}
	if !native {
		return fmt.Errorf("%s: %w: over HTTP each statement is a request of its own, and a restart of ClickHouse between two goes unnoticed, so the %s could act after another run took its lock over; point CLICKHOUSE_URL at ClickHouse's native port, as clickhouse://host:9000/db",
			r.label, ErrNotNative, what)
	}
	return nil
}

// nativeInterface is system.processes' interface for a query that came over
// the native protocol.
const nativeInterface = 1

// overNative reports whether db speaks ClickHouse's native protocol. Reading
// system.processes takes a grant that nothing else in a run needs, so for a user
// without it the query's Host header tells, which every HTTP request carries and
// no native query does. Reading that takes a setting a profile can lock, so it
// comes second.
func overNative(ctx context.Context, db querier) (bool, error) {
	var iface uint8
	perr := db.QueryRowContext(ctx, "SELECT interface FROM system.processes WHERE query_id = queryID()").Scan(&iface)
	if perr == nil {
		return iface == nativeInterface, nil
	}
	var host string
	if err := db.QueryRowContext(ctx, "SELECT getClientHTTPHeader('Host') SETTINGS allow_get_client_http_header = 1").Scan(&host); err != nil {
		return false, fmt.Errorf("%w; %w", perr, err)
	}
	return host == "", nil
}

// build is Build once the lock is held. It checks the lock before each change
// it makes, as the backfill does before each month.
func (r *Rollup) build(ctx context.Context, db querier, truncate bool, s settings) error {
	if !truncate {
		if err := r.refuseInUse(ctx, db); err != nil {
			return err
		}
	}
	if err := s.held(ctx); err != nil {
		return err
	}
	if err := r.clear(ctx, db); err != nil {
		return err
	}
	dst := into{table: r.table, view: r.buildingView()}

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
		if err := s.held(ctx); err != nil {
			return err
		}
		if err := r.createView(ctx, db, dst, ""); err != nil {
			return err
		}
		running, err := insertsRunning(ctx, db)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			// Reading system.processes takes a grant that nothing else here
			// needs, and a cutover needs no such check.
			slog.WarnContext(ctx, "can't tell whether events are being written; building "+r.label+" with a cutover",
				slogx.Error(err))
		} else {
			if !running {
				if empty, err = eventsEmpty(ctx, db); err != nil {
					return err
				}
				if empty {
					return r.finishHeld(ctx, db, s)
				}
			}
			slog.InfoContext(ctx, "events are being written; building "+r.label+" with a cutover")
		}
		if err := s.held(ctx); err != nil {
			return err
		}
		if err := r.clear(ctx, db); err != nil {
			return err
		}
	}
	if err := r.fill(ctx, db, dst, s); err != nil {
		return err
	}
	return r.finishHeld(ctx, db, s)
}

// finishHeld finishes the build if the lock still names it.
func (r *Rollup) finishHeld(ctx context.Context, db querier, s settings) error {
	if err := s.held(ctx); err != nil {
		return err
	}
	return r.finish(ctx, db)
}

// refuseInUse returns ErrInUse while the rollup holds rows or has a view.
func (r *Rollup) refuseInUse(ctx context.Context, db querier) error {
	var rows, views uint64
	if err := db.QueryRowContext(ctx, "SELECT count() FROM "+r.table+plainRead).Scan(&rows); err != nil {
		return fmt.Errorf("count %s: %w", r.table, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name IN ('"+
		r.View()+"', '"+r.buildingView()+"')"+plainRead).Scan(&views); err != nil {
		return fmt.Errorf("look up %s: %w", r.View(), err)
	}
	if rows > 0 || views > 0 {
		return fmt.Errorf("%s is %w (%d rows): turn PUG_ROLLUP_30M_ENABLED off on every server, then rebuild with truncate",
			r.label, ErrInUse, rows)
	}
	return nil
}

// settings are a build's Options with their defaults filled in, and the check
// of its lock.
type settings struct {
	lead, settle time.Duration
	maxMemory    uint64
	maxTime      time.Duration
	// timeFixedAt is the max_execution_time the user's profile fixes, where
	// maxTime is the deadline that sends it.
	timeFixedAt time.Duration
	wait        func(ctx context.Context, until time.Time) error
	held        func(ctx context.Context) error
}

// check refuses a negative MaxExecutionTime before a run touches the database:
// it means nothing, and a build would empty the rollup, then stop at its first
// month on a deadline already past.
func (o Options) check(label string) error {
	if o.MaxExecutionTime < 0 {
		return fmt.Errorf("%s: a negative max execution time, %s: give a positive duration, or 0 for the default", label, o.MaxExecutionTime)
	}
	return nil
}

// settings returns o's settings for a run holding l, waiting on db's clock
// unless o.Wait is set, with deletes set for a run that queues deletes. It
// refuses, before the run changes anything, what the ClickHouse user's profile
// would refuse the run's statements: a time limit over the profile's cap
// (monthTime), and a value of another setting the run sends that the profile's
// limits exclude (refuseProfile).
func (r *Rollup) settings(ctx context.Context, db querier, l *runLock, o Options, deletes bool) (settings, error) {
	p, err := readProfile(ctx, db)
	if err != nil {
		return settings{}, fmt.Errorf("%s: %w", r.label, err)
	}
	maxMemory := o.MaxMemoryUsage
	if maxMemory == 0 {
		maxMemory = DefaultMaxMemory
	}
	if err := r.refuseProfile(p, maxMemory, deletes, o.Truncate); err != nil {
		return settings{}, err
	}
	maxTime, err := r.monthTime(ctx, o.MaxExecutionTime, p)
	if err != nil {
		return settings{}, err
	}
	s := settings{lead: o.Lead, settle: o.Settle, maxMemory: maxMemory, maxTime: maxTime, wait: o.Wait, held: l.held}
	if p.timeFixed && maxTime > 0 {
		s.timeFixedAt = p.timeFixedAt
	}
	if s.lead == 0 {
		s.lead = defaultLead
	}
	if s.settle == 0 {
		s.settle = defaultSettle
	}
	if s.wait == nil {
		s.wait = func(ctx context.Context, until time.Time) error { return waitForClickHouse(ctx, db, until) }
	}
	return s, nil
}

// overflowModes are ClickHouse's settings that say what a read does past one of
// its limits, such as max_rows_to_group_by or max_result_rows, which a profile
// can set: under break, or any for a GROUP BY, the read returns part of its
// answer and succeeds. ClickHouse 26.3 has these eleven, as 26.5 and 26.8 do. A
// run sends each as throw on every read it acts on (throwOnOverflow), and
// refuses a profile whose limits exclude throw (refuseProfile).
var overflowModes = []string{
	"read_overflow_mode", "read_overflow_mode_leaf", "group_by_overflow_mode", "sort_overflow_mode",
	"result_overflow_mode", "timeout_overflow_mode", "timeout_overflow_mode_leaf", "set_overflow_mode",
	"join_overflow_mode", "transfer_overflow_mode", "distinct_overflow_mode",
}

// throwOnOverflow sets every overflow mode to throw.
var throwOnOverflow = func() string {
	modes := make([]string, len(overflowModes))
	for i, m := range overflowModes {
		modes[i] = m + " = 'throw'"
	}
	return strings.Join(modes, ", ")
}()

// plainRead is the SETTINGS clause of every read of a table that a run acts on,
// from the check of its profile on (settings): of events, a rollup and the
// system tables, but for a rebuild's reads of events' floors (eventsRead).
// Each throws past a limit (overflowModes), reads the rows its
// parts hold, those an unfinished delete will remove included, though a profile
// can turn apply_mutations_on_fly on, and leaves the query condition cache
// alone, which a read that applied deletes on the fly can fill with granules
// it read as empty, hiding their rows from later reads. A read fails under a
// profile that fixes one of these settings to another value, so the reads that
// can run where the profile wasn't checked go without it: the lock's, which
// the release of a run its profile refused sends, as a drop does, and those
// before the check. So do the reads of the database's engine and of whether
// the rollup is built, whose query the server's startup check shares.
var plainRead = "\nSETTINGS apply_mutations_on_fly = 0, use_query_condition_cache = 0, " + throwOnOverflow

// profileSettings are the settings a run sends whose limits in the user's
// profile it reads.
var profileSettings = append([]string{
	"max_execution_time", "apply_mutations_on_fly", "use_query_condition_cache", "max_bytes_before_external_group_by", "optimize_on_insert",
	"max_memory_usage", "mutations_sync", "max_table_size_to_drop",
}, overflowModes...)

// liftDropLimit ends each statement that drops or empties one of the rollup's
// tables. ClickHouse refuses to drop or empty a MergeTree table past
// max_table_size_to_drop, 50 GB unless the server sets it, which a rollup's
// table can pass. A run drops or empties only the rollup's own tables: a
// rebuild's copy and the table it swapped out, and the table a build starts
// over or Drop empties. Every run, Drop included, refuses a profile that
// refuses it (dropSent) before it changes anything.
const liftDropLimit = " SETTINGS max_table_size_to_drop = 0"

// dropSent is the setting liftDropLimit sends.
var dropSent = sent{"max_table_size_to_drop", []string{"0"},
	"it drops or empties only the rollup's own tables, a rebuild's copy and the table it swapped out, and the table a build starts over or a drop empties, which ClickHouse refuses past its size limit otherwise"}

// spillAt is the size at which a month's GROUP BY spills to disk under a
// max_memory_usage of maxMemory: half of it, which leaves the other half for
// the rest of the INSERT and for merging what spilled. On 26.5 and 26.8 a GROUP
// BY spills at max_bytes_before_external_group_by whatever
// max_bytes_ratio_before_external_group_by says.
//
// The INSERT also turns optimize_on_insert off, so it writes each block as it
// comes rather than first merging the block's rows that share a sorting key:
// that merge copies the block, up to about a million rows, and for the event
// rollup the copy needed more than a GiB more, which no spill saves. Nothing
// reads a rollup as if a key had one row: live inserts leave many parts with
// the same keys, and every read sums across them, so a part that held a key
// twice would cost only merge work.
func spillAt(maxMemory uint64) uint64 { return maxMemory / 2 }

// profile is what the ClickHouse user's profile lets a run send: clickhouse-go
// sends a month's deadline on as max_execution_time (backfillMonth), and the
// run's reads set the rest of profileSettings.
type profile struct {
	// capped is set where the profile caps max_execution_time, at timeCap.
	capped  bool
	timeCap time.Duration
	// floored is set where the profile sets a minimum on max_execution_time,
	// at timeMin.
	floored bool
	timeMin time.Duration
	// timeFixed is set where the user can't change max_execution_time, which
	// the profile sets to timeFixedAt.
	timeFixed   bool
	timeFixedAt time.Duration
	// timeDisallowed holds the values of max_execution_time the profile
	// refuses.
	timeDisallowed []time.Duration
	// limits maps each other setting of profileSettings that the profile
	// limits to what it says of it.
	limits map[string]limit
}

// limit is what a user's profile says of a setting it limits, as
// system.settings shows it: the setting's value, and whether the user can't
// change it, or the profile's minimum and maximum, empty where it sets none,
// and the values it refuses. ClickHouse checks a value a statement sends
// against none of these where it is the setting's own value.
type limit struct {
	value      string
	fixed      bool
	min, max   string
	disallowed []string
}

// sent is a setting a run sends, other than max_execution_time, which
// monthTime checks: the values the run sends, and why it sends them.
type sent struct {
	name   string
	values []string
	why    string
}

// sends lists the settings a run sends under a memory cap of maxMemory, with
// deletes set for a rebuild, which queues deletes.
func sends(maxMemory uint64, deletes bool) []sent {
	out := make([]sent, 0, len(overflowModes)+7)
	for _, mode := range overflowModes {
		out = append(out, sent{mode, []string{"throw"},
			"under another mode, a read past one of the profile's limits would return part of its answer and succeed, and the run would act on that part"})
	}
	out = append(out,
		sent{"apply_mutations_on_fly", []string{"1", "0"},
			"the backfill turns it on, so it reads events without the rows of deletes still running, and the reads that find what purge and retention deleted from the rollup turn it off, so they see a delete still running"},
		sent{"use_query_condition_cache", []string{"0"},
			"the backfill, which applies deletes still running on events, would otherwise fill the cache with granules it read as empty, hiding their rows from later reads"},
		sent{"optimize_on_insert", []string{"0"},
			"each month's INSERT turns it off, since the merge on insert copies each block it writes, which can need more memory than the GROUP BY"},
		sent{"max_memory_usage", []string{strconv.FormatUint(maxMemory, 10)},
			"each month's INSERT sets it, to --max-memory-usage or the default"},
		sent{"max_bytes_before_external_group_by", []string{strconv.FormatUint(spillAt(maxMemory), 10)},
			"each month's INSERT sets it to half its max_memory_usage, so a month whose GROUP BY outgrows that spills to disk rather than failing"},
		dropSent,
	)
	if deletes {
		out = append(out, sent{"mutations_sync", []string{"0"},
			"a rebuild queues its deletes without waiting for them, and waits for them itself, at most 10 minutes"})
	}
	return out
}

// refuseProfile refuses a profile that would refuse a value the run sends
// (sends), naming each such value, the setting, the limit and how to allow
// the value for the user: for max_memory_usage and
// max_bytes_before_external_group_by, also the --max-memory-usage that meets
// the limits on both (memoryFix), on a rebuild-rollup that truncates where
// the run did.
func (r *Rollup) refuseProfile(p profile, maxMemory uint64, deletes, truncate bool) error {
	var errs []error
	for _, s := range sends(maxMemory, deletes) {
		for _, v := range s.values {
			what, fix := p.refusal(s.name, v)
			if what == "" {
				continue
			}
			if s.name == "max_memory_usage" || s.name == "max_bytes_before_external_group_by" {
				fix = r.memoryFix(p, maxMemory, truncate, fix)
			}
			errs = append(errs, fmt.Errorf("%s: the ClickHouse user's profile %s, and the run sends %s = %s: %s; %s",
				r.label, what, s.name, v, s.why, fix))
		}
	}
	return errors.Join(errs...)
}

// refusal says what in p refuses a statement that sends name = v, and how to
// allow v for the user, led by the value, or returns empty strings where
// nothing does. ClickHouse checks no limit on a value that is the setting's
// own.
func (p profile) refusal(name, v string) (what, fix string) {
	l, ok := p.limits[name]
	if !ok || compareSetting(name, v, l.value) == 0 {
		return "", ""
	}
	switch {
	case l.fixed:
		what, fix = fmt.Sprintf("sets %s to %s and doesn't let it change", name, l.value), "let the user set it"
	case l.min != "" && l.max != "" && compareSetting(name, l.max, l.min) < 0:
		what = fmt.Sprintf("sets a maximum on %s, %s, under its minimum, %s, so it can't change", name, l.max, l.min)
		fix = "set its minimum to at most " + v + " and its maximum to at least " + v
	case l.min != "" && compareSetting(name, v, l.min) < 0:
		what, fix = fmt.Sprintf("sets a minimum of %s on %s", l.min, name), "lower the minimum to "+v+", or drop it"
	case l.max != "" && compareSetting(name, v, l.max) > 0:
		what, fix = fmt.Sprintf("sets a maximum of %s on %s", l.max, name), "raise the maximum to "+v+", or drop it"
	case slices.ContainsFunc(l.disallowed, func(d string) bool { return compareSetting(name, v, d) == 0 }):
		what, fix = fmt.Sprintf("refuses %s for %s", v, name), "take "+v+" off the values it refuses"
	default:
		return "", ""
	}
	return what, "allow " + name + " = " + v + " for this user: " + fix
}

// compareSetting compares two values of the setting name as ClickHouse does
// against a limit: an overflow mode's by its name, and any other setting a
// run sends as a number, which userProfile checks each of its limits reads
// as.
func compareSetting(name, a, b string) int {
	if !slices.Contains(overflowModes, name) {
		x, xerr := strconv.ParseUint(a, 10, 64)
		y, yerr := strconv.ParseUint(b, 10, 64)
		if xerr == nil && yerr == nil {
			return cmp.Compare(x, y)
		}
	}
	return strings.Compare(a, b)
}

// memoryFix says how to run under p's limits on max_memory_usage and
// max_bytes_before_external_group_by, both of which --max-memory-usage sets,
// the second to half the first: the flag at the value nearest maxMemory that
// meets them, with --truncate where truncate is set, or else the profile's
// change, which fix says. The caps that meet the limits run in stretches
// that end at a minimum or a maximum, or next to a cap the profile refuses
// or whose spill it refuses, so the nearest is maxMemory held inside the
// minimums and maximums, or one next to such a cap. It tries those, nearest
// first, and each setting's own value, which ClickHouse checks no limit on.
func (r *Rollup) memoryFix(p profile, maxMemory uint64, truncate bool, fix string) string {
	// A cap's spill is half of it, rounded down, so the caps whose spill is n
	// are double(n) and double(n)+1, each kept inside a uint64.
	double := func(n uint64) uint64 { return min(n, math.MaxUint64/2) * 2 }
	lo, hi := uint64(1), uint64(math.MaxUint64)
	var candidates []uint64
	if l, ok := p.limits["max_memory_usage"]; ok {
		at, _ := strconv.ParseUint(l.value, 10, 64)
		candidates = append(candidates, at)
		if l.fixed {
			lo, hi = max(lo, at), min(hi, at)
		}
		if n, err := strconv.ParseUint(l.min, 10, 64); err == nil {
			lo = max(lo, n)
		}
		if n, err := strconv.ParseUint(l.max, 10, 64); err == nil {
			hi = min(hi, n)
		}
		for _, v := range l.disallowed {
			n, _ := strconv.ParseUint(v, 10, 64)
			if n > 0 {
				candidates = append(candidates, n-1)
			}
			if n < math.MaxUint64 {
				candidates = append(candidates, n+1)
			}
		}
	}
	if l, ok := p.limits["max_bytes_before_external_group_by"]; ok {
		at, _ := strconv.ParseUint(l.value, 10, 64)
		candidates = append(candidates, double(at))
		if l.fixed {
			lo, hi = max(lo, double(at)), min(hi, double(at)+1)
		}
		if n, err := strconv.ParseUint(l.min, 10, 64); err == nil {
			lo = max(lo, double(n))
		}
		if n, err := strconv.ParseUint(l.max, 10, 64); err == nil {
			hi = min(hi, double(n)+1)
		}
		// The highest cap whose spill is under a refused one, and the lowest
		// whose spill is over it.
		for _, v := range l.disallowed {
			n, _ := strconv.ParseUint(v, 10, 64)
			if n > 0 {
				candidates = append(candidates, double(n-1)+1)
			}
			if n < math.MaxUint64 {
				candidates = append(candidates, double(n+1))
			}
		}
	}
	if lo <= hi {
		candidates = append([]uint64{min(max(maxMemory, lo), hi)}, candidates...)
	}
	// Nearest maxMemory first, a tie in the order above.
	distance := func(c uint64) uint64 { return max(c, maxMemory) - min(c, maxMemory) }
	slices.SortStableFunc(candidates, func(a, b uint64) int { return cmp.Compare(distance(a), distance(b)) })
	for _, c := range candidates {
		if c == 0 {
			continue
		}
		mem, _ := p.refusal("max_memory_usage", strconv.FormatUint(c, 10))
		spill, _ := p.refusal("max_bytes_before_external_group_by", strconv.FormatUint(spillAt(c), 10))
		if mem == "" && spill == "" {
			command := "pug clickhouse rebuild-rollup --rollup " + r.flag
			if truncate {
				command += " --truncate"
			}
			return fmt.Sprintf("run %s --max-memory-usage %d, or %s", command, c, fix)
		}
	}
	return fix + "; no --max-memory-usage meets its limits on both max_memory_usage and max_bytes_before_external_group_by, which each month's INSERT sets to half of it"
}

// userProfile reads the user's profile from system.settings, which every user
// can read. max_execution_time takes fractions of a second, so its cap, its
// minimum, a value the user can't change and the values it refuses do.
func userProfile(ctx context.Context, db querier) (profile, error) {
	rows, err := db.QueryContext(ctx, "SELECT name, value, min, max, disallowed_values, readonly FROM system.settings WHERE name IN ('"+
		strings.Join(profileSettings, "', '")+"')")
	if err != nil {
		return profile{}, fmt.Errorf("read which settings the ClickHouse user can change: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var p profile
	for rows.Next() {
		var (
			name, value        string
			minValue, capValue sql.NullString
			disallowed         []string
			readonly           uint8
		)
		if err := rows.Scan(&name, &value, &minValue, &capValue, &disallowed, &readonly); err != nil {
			return profile{}, fmt.Errorf("read which settings the ClickHouse user can change: %w", err)
		}
		switch name {
		case "max_execution_time":
			if p.timeFixed = readonly != 0; p.timeFixed {
				if _, p.timeFixedAt, err = seconds(sql.NullString{String: value, Valid: true}, "fixed value"); err != nil {
					return profile{}, err
				}
			}
			if p.floored, p.timeMin, err = seconds(minValue, "minimum"); err != nil {
				return profile{}, err
			}
			if p.capped, p.timeCap, err = seconds(capValue, "cap"); err != nil {
				return profile{}, err
			}
			for _, v := range disallowed {
				_, d, err := seconds(sql.NullString{String: v, Valid: true}, "refused value")
				if err != nil {
					return profile{}, err
				}
				p.timeDisallowed = append(p.timeDisallowed, d)
			}
		default:
			l := limit{value: value, fixed: readonly != 0, min: minValue.String, max: capValue.String}
			if len(disallowed) > 0 {
				l.disallowed = disallowed
			}
			if err := l.check(name); err != nil {
				return profile{}, err
			}
			if !l.fixed && l.min == "" && l.max == "" && l.disallowed == nil {
				continue
			}
			if p.limits == nil {
				p.limits = map[string]limit{}
			}
			p.limits[name] = l
		}
	}
	if err := rows.Err(); err != nil {
		return profile{}, fmt.Errorf("read which settings the ClickHouse user can change: %w", err)
	}
	return p, nil
}

// check returns an error unless each of l's values reads as a number, as
// compareSetting reads them, for a setting other than an overflow mode.
func (l limit) check(name string) error {
	if slices.Contains(overflowModes, name) {
		return nil
	}
	values := append([]string{l.value}, l.disallowed...)
	for _, bound := range []string{l.min, l.max} {
		if bound != "" {
			values = append(values, bound)
		}
	}
	for _, v := range values {
		if _, err := strconv.ParseUint(v, 10, 64); err != nil {
			return fmt.Errorf("read the profile's limits on %s: %q: %w", name, v, err)
		}
	}
	return nil
}

// seconds reads a bound on max_execution_time in system.settings, the bound
// what names it, and reports whether the profile sets one.
func seconds(v sql.NullString, what string) (bool, time.Duration, error) {
	if !v.Valid {
		return false, 0, nil
	}
	s, err := strconv.ParseFloat(v.String, 64)
	if err != nil {
		return false, 0, fmt.Errorf("read the profile's %s on max_execution_time, %q: %w", what, v.String, err)
	}
	return true, time.Duration(s * float64(time.Second)), nil
}

// fixedSlack is how far under the max_execution_time a profile fixes a month's
// deadline is (fixedDeadline).
const fixedSlack = 4*time.Second + time.Millisecond

// fixedDeadline returns the deadline each month's INSERT runs under where the
// user's profile fixes max_execution_time at fixed, and whether there is one.
// clickhouse-go sends a deadline on as max_execution_time, the seconds left
// plus 5, truncated, and the profile refuses any value but its own. A deadline
// fixedSlack under a whole number of seconds sends that number for up to a
// second after it is set, and backfillMonth sets it immediately before it
// sends the INSERT on the run's one connection, so the INSERT goes out within
// microseconds. One that stalled for a second would send a second less, which
// the profile refuses (SETTING_CONSTRAINT_VIOLATION): the month fails, loudly,
// and a run again repairs it, as for any failed month. No deadline sends a
// value of 0, no limit, or a fraction of a second, and none is set under 7
// seconds, which would leave a month under 3: a month then runs under no
// deadline of its own, and CLICKHOUSE_URL's read_timeout bounds it.
func fixedDeadline(fixed time.Duration) (time.Duration, bool) {
	if fixed < 7*time.Second || fixed%time.Second != 0 {
		return 0, false
	}
	return fixed - fixedSlack, true
}

// capSlack is how far under a profile's cap on max_execution_time a month's
// deadline stays: clickhouse-go sends a deadline's whole seconds left plus 5,
// and the last second covers the rounding. A deadline at a profile's minimum
// or over it sends more than the minimum, by the 4 seconds or so the 5 leave
// once a statement goes out.
const capSlack = 6 * time.Second

// monthTime returns the deadline each month's INSERT runs under, given the time
// asked for, 0 for the default, or 0 for none. Under a profile that caps
// max_execution_time, a default the cap wouldn't allow drops under it, and a
// time asked for over it is refused. Under one that sets a minimum, a default
// under it rises to it, and a time asked for under it is refused. Under one
// that doesn't let the user change max_execution_time, a time asked for is
// refused, and a month runs under the deadline that sends the profile's value
// (fixedDeadline), or, where none does, under no deadline of its own: the
// profile's max_execution_time and CLICKHOUSE_URL's read_timeout bound it.
// Under one that refuses the max_execution_time a deadline sends, that
// deadline is refused (refuseTime).
func (r *Rollup) monthTime(ctx context.Context, asked time.Duration, p profile) (time.Duration, error) {
	if p.timeFixed {
		if asked != 0 {
			return 0, fmt.Errorf("%s: the ClickHouse user's profile doesn't let it change max_execution_time, which --max-execution-time sets: drop the flag; a month then runs under the profile's max_execution_time",
				r.label)
		}
		if d, ok := fixedDeadline(p.timeFixedAt); ok {
			slog.InfoContext(ctx, "the ClickHouse user can't change max_execution_time, so each month of "+r.label+" runs under the profile's, less the 4 seconds clickhouse-go adds to a deadline",
				slog.Duration("max_execution_time", p.timeFixedAt), slog.Duration("deadline", d))
			return d, nil
		}
		slog.InfoContext(ctx, "the ClickHouse user can't change max_execution_time, and no deadline clickhouse-go sends gives the profile's, so each month of "+r.label+" runs under the profile's max_execution_time and CLICKHOUSE_URL's read_timeout, 300 seconds unless set",
			slog.Duration("max_execution_time", p.timeFixedAt))
		return 0, nil
	}
	limit := time.Duration(math.MaxInt64)
	if p.capped {
		if limit = p.timeCap - capSlack; limit <= time.Second {
			return 0, fmt.Errorf("%s: the ClickHouse user's profile caps max_execution_time at %s, which leaves a month's INSERT no time: clickhouse-go sends a deadline plus 5 seconds; raise the cap",
				r.label, p.timeCap)
		}
	}
	if p.floored && p.timeMin > limit {
		return 0, fmt.Errorf("%s: the ClickHouse user's profile sets max_execution_time to at least %s and at most %s, which leaves a month's INSERT no deadline clickhouse-go can send: it sends a deadline plus 5 seconds, so the deadline must be at least %s and at most %s; lower the minimum or raise the cap",
			r.label, p.timeMin, p.timeCap, p.timeMin, limit)
	}
	switch {
	case asked == 0 && DefaultMaxExecutionTime > limit:
		slog.InfoContext(ctx, "the ClickHouse user's profile caps max_execution_time, so each month of "+r.label+" runs under a shorter time limit than the default",
			slog.Duration("cap", p.timeCap), slog.Duration("limit", limit))
		return r.refuseTime(limit, p)
	case asked == 0 && p.floored && DefaultMaxExecutionTime < p.timeMin:
		slog.InfoContext(ctx, "the ClickHouse user's profile sets a minimum on max_execution_time, so each month of "+r.label+" runs under a longer time limit than the default",
			slog.Duration("minimum", p.timeMin))
		return r.refuseTime(p.timeMin, p)
	case asked == 0:
		return r.refuseTime(DefaultMaxExecutionTime, p)
	case asked > limit:
		return 0, fmt.Errorf("%s: --max-execution-time %s is more than the ClickHouse user's profile allows: it caps max_execution_time at %s, and clickhouse-go sends a deadline plus 5 seconds, so give at most %s",
			r.label, asked, p.timeCap, limit)
	case p.floored && asked < p.timeMin:
		return 0, fmt.Errorf("%s: --max-execution-time %s is less than the ClickHouse user's profile allows: it sets max_execution_time to at least %s, so give at least %s",
			r.label, asked, p.timeMin, p.timeMin)
	}
	return r.refuseTime(asked, p)
}

// refuseTime returns d, the deadline a month's INSERT runs under, unless p
// refuses the max_execution_time it sends. clickhouse-go sends the seconds
// left plus 5, truncated, and backfillMonth sends the INSERT within a second
// of setting the deadline (fixedDeadline), so a deadline of whole seconds sends
// it plus 4 seconds, and one with a fraction one of the two whole numbers of
// seconds 4 to 5 seconds over it. A refused deadline is refused before the run
// changes anything, rather than moved to one the profile takes.
func (r *Rollup) refuseTime(d time.Duration, p profile) (time.Duration, error) {
	lo, hi := (d+4*time.Second)/time.Second, (d+5*time.Second-1)/time.Second
	for _, refused := range p.timeDisallowed {
		if n := refused / time.Second; refused%time.Second == 0 && n >= lo && n <= hi {
			return 0, fmt.Errorf("%s: the ClickHouse user's profile refuses %d for max_execution_time, which each month's INSERT sends under a deadline of %s, since clickhouse-go sends a deadline plus 5 seconds, truncated: take %d off the values it refuses, or give another --max-execution-time",
				r.label, int64(n), d, int64(n))
		}
	}
	return d, nil
}

// fill fills dst from events on a cutover: dst's view takes the rows stamped at
// or after it, and the backfill the rows stamped before it, one UTC month of
// occur_time at a time.
func (r *Rollup) fill(ctx context.Context, db querier, dst into, s settings) error {
	cutover, err := r.startView(ctx, db, dst, s)
	if err != nil {
		return err
	}
	return r.backfill(ctx, db, dst, cutover, s)
}

// startView creates dst's view on a cutover, and returns the cutover.
func (r *Rollup) startView(ctx context.Context, db querier, dst into, s settings) (time.Time, error) {
	if err := s.held(ctx); err != nil {
		return time.Time{}, err
	}
	cutover, err := r.createViewBeforeCutover(ctx, db, dst, s.lead)
	if err != nil {
		return time.Time{}, err
	}
	slog.InfoContext(ctx, "created the view of "+r.label+"; the backfill starts once ClickHouse's clock passes the cutover by the settle",
		slog.String("view", dst.view), slog.Time("cutover", cutover), slog.Duration("settle", s.settle))
	return cutover, nil
}

// backfill waits until ClickHouse's clock is the settle past cutover, then
// inserts into dst every event stamped before it (backfillSettled).
func (r *Rollup) backfill(ctx context.Context, db querier, dst into, cutover time.Time, s settings) error {
	if err := settle(ctx, cutover, s); err != nil {
		return err
	}
	return r.backfillSettled(ctx, db, dst, cutover, s)
}

// settle waits until ClickHouse's clock is the settle past cutover, by which
// every insert stamped before the cutover has committed (defaultSettle).
func settle(ctx context.Context, cutover time.Time, s settings) error {
	if err := s.wait(ctx, cutover.Add(s.settle)); err != nil {
		return fmt.Errorf("wait for the cutover: %w", err)
	}
	return nil
}

// backfillSettled inserts into dst every event stamped before cutover, one UTC
// month of occur_time at a time, each once the lock still names the run.
func (r *Rollup) backfillSettled(ctx context.Context, db querier, dst into, cutover time.Time, s settings) error {
	months, err := backfillMonths(ctx, db, cutover)
	if err != nil {
		return err
	}
	query := r.backfillQuery(dst)
	for _, from := range months {
		if err := s.held(ctx); err != nil {
			return err
		}
		if err := r.backfillMonth(ctx, db, query, dst, cutover, from, s); err != nil {
			return err
		}
	}
	return nil
}

// backfillMonth runs query for the UTC month from, under a deadline of its own,
// s.maxTime from its start. clickhouse-go bounds a statement otherwise only by
// its connection's read timeout, 300 seconds by default, which it sets once as
// the statement starts and never renews while ClickHouse works: a longer month
// broke the connection on every run. A deadline replaces that timeout, and
// clickhouse-go sends it on as max_execution_time, a few seconds later, so
// ClickHouse stops the INSERT too. The flags its errors name are pug migrate's
// only way past the month, since it can raise neither bound, and its rerun stops
// at the same month. Where the user's profile doesn't let it change
// max_execution_time, s.maxTime is the deadline that sends the profile's value
// (fixedDeadline), set immediately before the INSERT goes out, or 0 where none
// does, and the month then runs under no deadline of its own, since the run's
// context has none: pug migrate and rebuild-rollup give it none.
func (r *Rollup) backfillMonth(ctx context.Context, db querier, query string, dst into, cutover, from time.Time, s settings) error {
	month := from.Format("2006-01")
	start := time.Now()
	mctx := ctx
	if s.maxTime > 0 {
		var cancel context.CancelFunc
		mctx, cancel = context.WithTimeout(ctx, s.maxTime)
		defer cancel()
	}
	_, err := db.ExecContext(mctx, query, cutover, from, from.AddDate(0, 1, 0), s.maxMemory, spillAt(s.maxMemory))
	// The connection's deadline is the month's: the driver may answer its own
	// timeout or a broken connection before the context says it expired.
	deadline, _ := mctx.Deadline()
	switch {
	case err == nil:
	case s.maxTime > 0 && ctx.Err() == nil && !time.Now().Before(deadline) && s.timeFixedAt > 0:
		return fmt.Errorf("backfill %s: %w: the month's INSERT ran past %s, all the time the ClickHouse user's profile leaves it: it sets max_execution_time to %s and doesn't let the user change it; raise it there and run again",
			month, context.DeadlineExceeded, s.maxTime, s.timeFixedAt)
	case s.maxTime > 0 && ctx.Err() == nil && !time.Now().Before(deadline):
		return fmt.Errorf("backfill %s: %w: the month's INSERT ran past %s; raise it with pug clickhouse rebuild-rollup --rollup %s --max-execution-time <duration>, adding --truncate to redo a build pug migrate left unfinished",
			month, context.DeadlineExceeded, s.maxTime, r.flag)
	case isCode(err, memoryLimitExceeded):
		return fmt.Errorf("backfill %s: %w: the month needs more than max_memory_usage %d; raise it with pug clickhouse rebuild-rollup --rollup %s --max-memory-usage <bytes>, adding --truncate to redo a build pug migrate left unfinished",
			month, err, s.maxMemory, r.flag)
	case s.maxTime == 0 && isCode(err, timeoutExceeded):
		return fmt.Errorf("backfill %s: %w: the month's INSERT ran past the max_execution_time of the ClickHouse user's profile, which doesn't let the user change it", month, err)
	case s.maxTime == 0 && ctx.Err() == nil && errors.Is(err, driver.ErrBadConn):
		return fmt.Errorf("backfill %s: %w: the month's connection broke after %s; if that is CLICKHOUSE_URL's read_timeout, 300 seconds unless set, raise it, as with ?read_timeout=2h: the ClickHouse user can't change max_execution_time, so the month has no deadline of its own to outlast it",
			month, err, time.Since(start).Round(time.Second))
	default:
		return fmt.Errorf("backfill %s: %w", month, err)
	}
	slog.InfoContext(ctx, "backfilled a month of "+r.label,
		slog.String("table", dst.table), slog.String("month", month),
		slog.Duration("took", time.Since(start).Round(time.Millisecond)))
	return nil
}

// viewAttempts is how many cutovers a build tries before it gives up on creating
// its view ahead of one.
const viewAttempts = 3

// createViewBeforeCutover creates dst's view with a cutover the lead past
// ClickHouse's clock, and returns the cutover once the view exists ahead of it.
// It reads the clock again after creating the view. If that clock has passed the
// cutover, an insert that began between the two carries an insert_time at or
// after the cutover but never writes to the view, so neither the view nor the
// backfill would count it: the build drops the view and tries a new cutover.
func (r *Rollup) createViewBeforeCutover(ctx context.Context, db querier, dst into, lead time.Duration) (time.Time, error) {
	for attempt := 1; ; attempt++ {
		now, err := clickHouseNow(ctx, db)
		if err != nil {
			return time.Time{}, err
		}
		cutover := ceilSecond(now.Add(lead))
		if err := r.createView(ctx, db, dst, "WHERE insert_time >= "+utcDateTime64(cutover)); err != nil {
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
			return time.Time{}, fmt.Errorf("%s's %w %d times running: ClickHouse took longer than the %s lead to create %s",
				r.label, ErrCutoverPassed, viewAttempts, lead, dst.view)
		}
		slog.WarnContext(ctx, "ClickHouse's clock passed the cutover before the view of "+r.label+" existed; trying a new cutover",
			slog.String("view", dst.view), slog.Time("cutover", cutover), slog.Time("clock", created))
		// The view may hold rows stamped from the cutover on, which the next
		// cutover's backfill counts: reset empties the table with it.
		if err := reset(ctx, db, dst); err != nil {
			return time.Time{}, err
		}
	}
}

// reset drops dst's view and empties its table, so a build into dst can start
// over.
func reset(ctx context.Context, db querier, dst into) error {
	if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+dst.view+" SYNC"); err != nil {
		return fmt.Errorf("drop %s: %w", dst.view, err)
	}
	if _, err := db.ExecContext(ctx, "TRUNCATE TABLE "+dst.table+" SYNC"+liftDropLimit); err != nil {
		return fmt.Errorf("truncate %s: %w", dst.table, err)
	}
	return nil
}

// Built reports whether a build has finished: whether the rollup's view exists.
func (r *Rollup) Built(ctx context.Context, db *sql.DB) (bool, error) { return r.built(ctx, db) }

// built is Built on a run's connection.
func (r *Rollup) built(ctx context.Context, db querier) (bool, error) {
	var n uint64
	if err := db.QueryRowContext(ctx, r.BuiltQuery()).Scan(&n); err != nil {
		return false, fmt.Errorf("look up %s: %w", r.View(), err)
	}
	return n > 0, nil
}

// Drop removes the rollup's views and a rebuild's copy, and empties its table,
// leaving the rollup as its table's migration created it. The down step of the
// migration that builds the rollup is it, so no view is left writing after it.
// It runs under the rollup's lock as a build does, so it refuses with
// ErrBuildRunning while a build or rebuild holds the lock: a run going on
// beside it could name its view after Drop had dropped it, over a table Drop
// had emptied. Like a build, it refuses a profile that refuses what it sends
// (dropSent), and checks that the lock still names it, before it clears
// anything.
func (r *Rollup) Drop(ctx context.Context, db *sql.DB) error {
	return r.run(ctx, db, "drop", func(ctx context.Context, c *sql.Conn, l *runLock) error {
		p, err := readProfile(ctx, c)
		if err != nil {
			return fmt.Errorf("%s: %w", r.label, err)
		}
		if what, fix := p.refusal(dropSent.name, dropSent.values[0]); what != "" {
			return fmt.Errorf("%s: the ClickHouse user's profile %s, and the drop sends %s = %s: %s; %s",
				r.label, what, dropSent.name, dropSent.values[0], dropSent.why, fix)
		}
		if err := l.held(ctx); err != nil {
			return err
		}
		return r.clear(ctx, c)
	})
}

// clear drops the rollup's views and a rebuild's copy, every view before the
// table it writes into, and empties the table. A build starts with it, under
// its lock. The views that write into the table drop with SYNC, so an insert
// still running through one can't write after the TRUNCATE.
func (r *Rollup) clear(ctx context.Context, db querier) error {
	for _, v := range []string{r.View(), r.buildingView()} {
		if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS "+v+" SYNC"); err != nil {
			return fmt.Errorf("drop %s: %w", v, err)
		}
	}
	if err := dropCopy(ctx, db, r.next(), true); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "TRUNCATE TABLE "+r.table+" SYNC"+liftDropLimit); err != nil {
		return fmt.Errorf("truncate %s: %w", r.table, err)
	}
	return nil
}

// createView creates dst's view over dst's table, with where between selectSQL
// and the GROUP BY.
func (r *Rollup) createView(ctx context.Context, db querier, dst into, where string) error {
	query := "CREATE MATERIALIZED VIEW " + dst.view + " TO " + dst.table + " AS\n" + r.viewQuery(where) //nolint:gosec // G202: dst names one of the package's own tables and views, never input.
	if _, err := db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("create %s: %w", dst.view, err)
	}
	return nil
}

// finish gives the building view the rollup's view name, which marks the build
// finished. Any error but ClickHouse's own means that its answer never arrived,
// and the view may have the name all the same. The error then says to look, since
// a rerun with Truncate would empty a finished rollup.
func (r *Rollup) finish(ctx context.Context, db querier) error {
	if _, err := db.ExecContext(ctx, "RENAME TABLE "+r.buildingView()+" TO "+r.View()); err != nil {
		err = fmt.Errorf("rename %s to %s: %w", r.buildingView(), r.View(), err)
		if _, refused := errors.AsType[*clickhouse.Exception](err); !refused {
			err = fmt.Errorf("%w: the build may have finished all the same: if %s exists it did, and there is nothing to rebuild", err, r.View())
		}
		return err
	}
	slog.InfoContext(ctx, "built "+r.label)
	return nil
}

// eventsEmpty reports whether events holds no row, reading at most one.
func eventsEmpty(ctx context.Context, db querier) (bool, error) {
	var n uint64
	if err := db.QueryRowContext(ctx, "SELECT count() FROM (SELECT 1 FROM events LIMIT 1)"+plainRead).Scan(&n); err != nil {
		return false, fmt.Errorf("look for events: %w", err)
	}
	return n == 0, nil
}

// insertsRunning reports whether system.processes lists an insert into this
// database that has begun and not yet committed: an INSERT query or an async
// insert's flush, run in this database or naming it. A flush runs in the
// server's default database, and its query names the table it writes. A query
// that holds the name for another reason costs only a cutover.
func insertsRunning(ctx context.Context, db querier) (bool, error) {
	var n uint64
	if err := db.QueryRowContext(ctx,
		"SELECT count() FROM system.processes WHERE query_kind IN ('Insert', 'AsyncInsertFlush')"+
			" AND (current_database = currentDatabase() OR position(query, currentDatabase()) > 0)"+plainRead).Scan(&n); err != nil {
		return false, fmt.Errorf("look for running inserts: %w", err)
	}
	return n > 0, nil
}

// backfillQuery inserts into dst the rows of one UTC month of occur_time
// stamped before the cutover; its arguments are the cutover, the month's first
// instant, the next month's, max_memory_usage and the size at which its GROUP
// BY spills to disk (spillAt). It names its columns, so a table that holds them
// in another order fills alike. The bounds compare as DateTime64, because
// ClickHouse prunes parts by a whole-second toDateTime bound on occur_time as
// if it were a second earlier: a part whose rows all sit in a month's last
// second would fall out of both months. It turns the merge on insert off
// (spillAt). It reads events with the deletes still running on them applied
// (apply_mutations_on_fly), so a row that purge, retention or erasure queued a
// delete of never reaches the rollup. Such a read fills the query condition
// cache with granules it read as empty, which hides their rows from a later
// read of the same condition until the deletes finish, so it leaves the cache
// alone. It throws past a limit, as the run's other reads do (plainRead).
func (r *Rollup) backfillQuery(dst into) string {
	return "INSERT INTO " + dst.table + " (" + r.columnList() + ")\n" + r.selectSQL +
		"\nWHERE insert_time < toDateTime64(?, 3, 'UTC')" +
		" AND occur_time >= toDateTime64(?, 3, 'UTC') AND occur_time < toDateTime64(?, 3, 'UTC')\n" +
		"GROUP BY " + r.keys + "\nSETTINGS max_memory_usage = ?, max_bytes_before_external_group_by = ?, optimize_on_insert = 0, " +
		"apply_mutations_on_fly = 1, use_query_condition_cache = 0, " + throwOnOverflow
}

// backfillMonths lists the UTC months of occur_time among rows stamped before
// the cutover, oldest first.
func backfillMonths(ctx context.Context, db querier, cutover time.Time) ([]time.Time, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT DISTINCT toYYYYMM(occur_time, 'UTC') AS m FROM events WHERE insert_time < toDateTime64(?, 3, 'UTC') ORDER BY m"+plainRead,
		cutover)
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
func clickHouseNow(ctx context.Context, db querier) (time.Time, error) {
	var ms int64
	if err := db.QueryRowContext(ctx, "SELECT toUnixTimestamp64Milli(now64(3))").Scan(&ms); err != nil {
		return time.Time{}, fmt.Errorf("read ClickHouse's clock: %w", err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

// waitForClickHouse returns once ClickHouse's clock has reached until. It sleeps
// for what that clock says is left and reads it again, so this host's clock
// never decides when the wait ends.
func waitForClickHouse(ctx context.Context, db querier, until time.Time) error {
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
