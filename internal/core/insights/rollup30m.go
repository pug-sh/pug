package insights

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// rollup30mTable is the 30-minute UTC rollup (migration 018), which migration
// 019 builds (package rollup30m).
const rollup30mTable = rollup30m.Table

// Rollup30mBuilt reports whether the 30-minute rollup is built in conn's
// database: whether a build, migration 019's or `pug clickhouse rebuild-rollup`'s,
// has finished. One still running or cut off part way doesn't count.
func Rollup30mBuilt(ctx context.Context, conn driver.Conn) (bool, error) {
	var n uint64
	if err := conn.QueryRow(ctx, rollup30m.BuiltQuery).Scan(&n); err != nil {
		return false, fmt.Errorf("look up %s: %w", rollup30m.View, err)
	}
	return n > 0, nil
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
