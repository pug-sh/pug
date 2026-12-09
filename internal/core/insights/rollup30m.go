package insights

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// rollup30mTable is the 30-minute UTC rollup (migration 018), and rollup30mMV the
// materialized view RebuildRollup30m creates over events to fill it.
const (
	rollup30mTable = "dashboard_event_rollup_30m"
	rollup30mMV    = "dashboard_event_rollup_30m_mv"
)

const (
	// Rollup30mLead is the time between a rebuild's start and its cutover. An
	// insert whose insert_time was assigned before the MV existed has an
	// insert_time before the cutover, so the backfill, not the MV, counts it. The
	// cutover needs no bucket alignment: a bucket it splits gets one part from each
	// side, which the AggregatingMergeTree merges like any two inserts.
	Rollup30mLead = 5 * time.Minute
	// Rollup30mSettle is how long past the cutover the backfill waits, so rows
	// stamped before the cutover but still in flight (an async insert's buffer)
	// are in events when it reads them.
	Rollup30mSettle = 2 * time.Minute
	// DefaultRollup30mMaxMemory caps each month's backfill INSERT.
	DefaultRollup30mMaxMemory uint64 = 4 << 30
)

// ErrRollup30mNotEmpty refuses a rebuild over a table that already holds rows:
// the rebuild truncates it, and a server with PUG_ROLLUP_30M_ENABLED on would
// serve partial numbers until it finishes.
var ErrRollup30mNotEmpty = errors.New("the 30-minute rollup already holds rows")

// rollup30mColumns is the table's column list, in rollup30mSelect's order.
const rollup30mColumns = "project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state"

const rollup30mGroupBy = "GROUP BY project_id, bucket, kind, dim_name, dim_value, cookieless, bot"

// rollup30mSelect is the SELECT both the MV and the backfill run over events,
// without its WHERE and GROUP BY. The dimensions are the daily MV's (migration
// 012), built from materializedDims and the promoted columns' expressions;
// TestRollup30mDimsMatchDailyMV pins the two lists together.
func rollup30mSelect() string {
	var b strings.Builder
	b.WriteString(`SELECT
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
    ('` + totalDimName + `', '')`)
	for _, dim := range materializedDims {
		fmt.Fprintf(&b, ",\n    ('%s', %s)", dim, chq.AutoPropertyProjectionFor(dim, "").StringSQL)
	}
	b.WriteString("\n] AS dim")
	return b.String()
}

// rollup30mCutover is Rollup30mLead after now, rounded up to a whole second, the
// precision of the literal it is written into.
func rollup30mCutover(now time.Time) time.Time {
	c := now.UTC().Add(Rollup30mLead)
	if t := c.Truncate(time.Second); !t.Equal(c) {
		return t.Add(time.Second)
	}
	return c
}

// RebuildOptions configures RebuildRollup30m.
type RebuildOptions struct {
	// Truncate allows a rebuild over a table that already holds rows.
	Truncate bool
	// MaxMemoryUsage caps each month's INSERT; 0 means DefaultRollup30mMaxMemory.
	MaxMemoryUsage uint64
	// Log receives one line per step; nil discards them.
	Log io.Writer
	// Now and Wait default to the clock and a sleep; tests replace them.
	Now  func() time.Time
	Wait func(ctx context.Context, until time.Time) error
}

// RebuildRollup30m fills the 30-minute rollup from scratch. It drops the MV and
// empties the table, creates the MV for rows whose insert_time is at or after a
// cutover, waits until the cutover has passed, then inserts every row stamped
// before it, one UTC month of occur_time at a time. Each event is then counted
// exactly once, on whichever side of the cutover ClickHouse stamped it, whatever
// its occur_time.
//
// A failure part way leaves the MV live and the table partial: run it again with
// Truncate. PUG_ROLLUP_30M_ENABLED must stay off on every server until it has
// finished.
func RebuildRollup30m(ctx context.Context, conn driver.Conn, opts RebuildOptions) error {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	wait := sleepUntil
	if opts.Wait != nil {
		wait = opts.Wait
	}
	maxMemory := opts.MaxMemoryUsage
	if maxMemory == 0 {
		maxMemory = DefaultRollup30mMaxMemory
	}
	logf := func(format string, args ...any) {
		if opts.Log != nil {
			_, _ = fmt.Fprintf(opts.Log, format+"\n", args...)
		}
	}

	var rows uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM "+rollup30mTable).Scan(&rows); err != nil {
		return fmt.Errorf("count %s: %w", rollup30mTable, err)
	}
	if rows > 0 && !opts.Truncate {
		return fmt.Errorf("%w (%d rows): turn PUG_ROLLUP_30M_ENABLED off everywhere, then rebuild with truncate", ErrRollup30mNotEmpty, rows)
	}

	if err := conn.Exec(ctx, "DROP VIEW IF EXISTS "+rollup30mMV+" SYNC"); err != nil {
		return fmt.Errorf("drop %s: %w", rollup30mMV, err)
	}
	if err := conn.Exec(ctx, "TRUNCATE TABLE "+rollup30mTable+" SYNC"); err != nil {
		return fmt.Errorf("truncate %s: %w", rollup30mTable, err)
	}

	cutover := rollup30mCutover(now())
	cutoverSQL := utcDateTime64(cutover)
	if err := conn.Exec(ctx, "CREATE MATERIALIZED VIEW "+rollup30mMV+" TO "+rollup30mTable+" AS\n"+
		rollup30mSelect()+"\nWHERE insert_time >= "+cutoverSQL+"\n"+rollup30mGroupBy); err != nil {
		return fmt.Errorf("create %s: %w", rollup30mMV, err)
	}
	logf("created %s for rows inserted from %s; backfilling earlier rows after %s",
		rollup30mMV, cutover.Format(time.RFC3339), cutover.Add(Rollup30mSettle).Format(time.RFC3339))

	if err := wait(ctx, cutover.Add(Rollup30mSettle)); err != nil {
		return fmt.Errorf("wait for the cutover: %w", err)
	}

	months, err := rollup30mMonths(ctx, conn, cutoverSQL)
	if err != nil {
		return err
	}
	for _, from := range months {
		to := from.AddDate(0, 1, 0)
		start := time.Now()
		if err := conn.Exec(ctx, "INSERT INTO "+rollup30mTable+" ("+rollup30mColumns+")\n"+
			rollup30mSelect()+"\nWHERE insert_time < "+cutoverSQL+
			" AND occur_time >= "+utcDateTime64(from)+" AND occur_time < "+utcDateTime64(to)+"\n"+
			rollup30mGroupBy+fmt.Sprintf("\nSETTINGS max_memory_usage = %d", maxMemory)); err != nil {
			return fmt.Errorf("backfill %s: %w", from.Format("2006-01"), err)
		}
		logf("backfilled %s in %s", from.Format("2006-01"), time.Since(start).Round(time.Millisecond))
	}
	logf("done: %d months", len(months))
	return nil
}

// Rollup30mBuilt reports whether the 30-minute rollup's MV exists in conn's
// database. Migration 018 creates only the table and RebuildRollup30m the MV that
// fills it, so a database that never ran the rebuild holds an empty table. The MV
// exists from the rebuild's start, so this can't tell a finished rebuild from one
// still running.
func Rollup30mBuilt(ctx context.Context, conn driver.Conn) (bool, error) {
	var n uint64
	if err := conn.QueryRow(ctx,
		"SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = ?", rollup30mMV).Scan(&n); err != nil {
		return false, fmt.Errorf("look up %s: %w", rollup30mMV, err)
	}
	return n > 0, nil
}

// rollup30mMonths lists the UTC months of occur_time among rows stamped before
// the cutover, oldest first.
func rollup30mMonths(ctx context.Context, conn driver.Conn, cutoverSQL string) ([]time.Time, error) {
	rows, err := conn.Query(ctx, "SELECT DISTINCT toYYYYMM(occur_time, 'UTC') AS m FROM events WHERE insert_time < "+
		cutoverSQL+" ORDER BY m")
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

// utcDateTime64 renders t as a ClickHouse UTC instant literal.
func utcDateTime64(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format("2006-01-02 15:04:05") + "', 3, 'UTC')"
}

func sleepUntil(ctx context.Context, until time.Time) error {
	d := time.Until(until)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// rollup30mGrain is the 30-minute table's bucket width.
const rollup30mGrain = 30 * time.Minute

// rollupChoice says which event rollup may serve a query: PUG_ROLLUP_30M_ENABLED.
type rollupChoice bool

const (
	// useDailyRollup is today's routing: the daily table serves "" and "UTC"
	// trends and segmentation, and top K in any zone, over UTC-midnight windows.
	useDailyRollup rollupChoice = false
	// use30mRollup lets only the 30-minute table serve, in any zone it can.
	use30mRollup rollupChoice = true
)

// eventRollupFor returns the rollup serving a trends or segmentation request,
// and false when it goes to raw events.
func eventRollupFor(req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (rollupSource, bool) {
	if choice == use30mRollup {
		return rollup30mSource, canUseEventRollup30m(req, now)
	}
	ok := utcBucketing(req.GetTimezone()) && canUseEventRollup(req.GetSpec(), req.GetGranularity()) &&
		rollupWindowAligned(req.GetTimeRange(), now)
	return dailyRollup, ok
}

// canUseEventRollup30m reports whether the 30-minute table serves a trends or
// segmentation request. Beyond the spec checks every rollup makes:
//   - the granularity is an hour or coarser;
//   - the window is on the 30-minute grid (rollup30mWindowAligned);
//   - every offset the zone takes over the window is a multiple of 30 minutes, and
//     every change of offset falls on a bucket boundary, so each of its local
//     hours and midnights is one. Asia/Kathmandu (+5:45) and Pacific/Chatham
//     (+12:45) go raw, and so does America/St_Johns before 2011, which changed
//     offset at 00:01 local.
func canUseEventRollup30m(req *insightsv1.QueryRequest, now time.Time) bool {
	// Minute buckets are finer than the table's.
	//exhaustive:ignore
	switch req.GetGranularity() {
	case insightsv1.Granularity_GRANULARITY_HOUR,
		insightsv1.Granularity_GRANULARITY_DAY,
		insightsv1.Granularity_GRANULARITY_WEEK,
		insightsv1.Granularity_GRANULARITY_MONTH:
	default:
		return false
	}
	if !eventRollupSpec(req.GetSpec()) || !rollup30mWindowAligned(req.GetTimeRange(), now) {
		return false
	}
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return false
	}
	tr := req.GetTimeRange()
	return tzx.OffsetsAligned(loc, rollup30mGrain, tr.GetFrom().AsTime(), tr.GetTo().AsTime())
}

// rollup30mLiveSlack is how far before now a to still reads as live. The app
// sends a live to from the browser's clock, which the server's now has passed by
// the request's flight time.
const rollup30mLiveSlack = 2 * time.Minute

// rollup30mWindowAligned is rollupWindowAligned on the 30-minute grid: from on a
// boundary, and to on one or live, at or after now less rollup30mLiveSlack. A live
// to is rounded up to the next boundary, so the rollup also counts what lies
// between to and that boundary: events of the request's flight time, and any
// dated ahead of the clock (device clock skew puts some there). Raw stops at to.
func rollup30mWindowAligned(tr *commonv1.TimeRange, now time.Time) bool {
	from := tr.GetFrom().AsTime().UTC()
	to := tr.GetTo().AsTime().UTC()
	if !from.Equal(from.Truncate(rollup30mGrain)) {
		return false
	}
	if to.Equal(to.Truncate(rollup30mGrain)) {
		return true
	}
	return !to.Before(now.Add(-rollup30mLiveSlack))
}

// normalizeInclusiveEnd returns req with a to one millisecond before a 30-minute
// UTC boundary moved onto it, and req itself otherwise. The app ends a closed
// preset (yesterday, last week) at 23:59:59.999 local, an inclusive end; as an
// exclusive one it drops the day's last millisecond and leaves the window off the
// grid. ExecuteQuery applies it with the 30-minute rollup on, before routing, so
// the raw and rollup paths read the same window.
func normalizeInclusiveEnd(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	to := req.GetTimeRange().GetTo().AsTime().UTC()
	end := to.Add(time.Millisecond)
	if to.Equal(to.Truncate(rollup30mGrain)) || !end.Equal(end.Truncate(rollup30mGrain)) {
		return req
	}
	out := proto.CloneOf(req)
	out.GetTimeRange().SetTo(timestamppb.New(end))
	return out
}
