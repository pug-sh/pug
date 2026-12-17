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

// RollupBuilt reports whether r is built in conn's database: whether a build,
// its migration's or `pug clickhouse rebuild-rollup`'s, has finished. One still
// running or cut off part way doesn't count.
func RollupBuilt(ctx context.Context, conn driver.Conn, r *rollup30m.Rollup) (bool, error) {
	var n uint64
	if err := conn.QueryRow(ctx, r.BuiltQuery()).Scan(&n); err != nil {
		return false, fmt.Errorf("look up %s: %w", r.View(), err)
	}
	return n > 0, nil
}

// rollup30mGrain is the 30-minute table's bucket width.
const rollup30mGrain = 30 * time.Minute

// rollupChoice says which rollups may serve a query, one bit each, which the
// server sets from PUG_ROLLUP_30M_ENABLED and the views it found built.
type rollupChoice uint8

const (
	// useDailyRollup, no bit set, is today's routing: the daily table serves ""
	// and "UTC" trends and segmentation, and top K in any zone, over UTC-midnight
	// windows. It is the empty set, so has(useDailyRollup) is always false:
	// compare a choice with it instead.
	useDailyRollup rollupChoice = 0
	// use30mRollup lets only the 30-minute event rollup serve what an event
	// rollup can, in any zone it can, and the daily table none of it.
	use30mRollup rollupChoice = 1 << 0
	// useNumericRollup lets the 30-minute numeric rollup serve SUM, AVG, MIN and
	// MAX of a custom property, which no event rollup holds.
	useNumericRollup rollupChoice = 1 << 1
)

// has reports whether c lets any of r serve.
func (c rollupChoice) has(r rollupChoice) bool { return c&r != 0 }

// with returns c with r's bits set when on, and cleared otherwise.
func (c rollupChoice) with(r rollupChoice, on bool) rollupChoice {
	if on {
		return c | r
	}
	return c &^ r
}

// queryWindow returns req as the routers read it: with the 30-minute event
// rollup on, its to moved onto the grid (normalizeInclusiveEnd), and otherwise
// as sent, the window every path reads with the setting off. The numeric rollup
// alone moves nothing, since an end it moved would also be an end the daily
// table can serve: it reads a partial bucket at the end from events, as it does
// at any end off the grid.
func (c rollupChoice) queryWindow(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	if c.has(use30mRollup) {
		return normalizeInclusiveEnd(req)
	}
	return req
}

// eventRollupFor returns the rollup serving a trends or segmentation request,
// and false when it goes to raw events.
func eventRollupFor(req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (rollupSource, bool) {
	if choice.has(use30mRollup) {
		split, ok := splitRollup30m(req.GetTimeRange(), now)
		if !ok || !canUseEventRollup30m(req, now) {
			return rollupSource{}, false
		}
		return rollup30mSource(split), true
	}
	ok := utcBucketing(req.GetTimezone()) && canUseEventRollup(req.GetSpec(), req.GetGranularity()) &&
		rollupWindowAligned(req.GetTimeRange(), now)
	return dailyRollup, ok
}

// canUseEventRollup30m reports whether the 30-minute table serves a trends or
// segmentation request: the spec checks every event rollup makes, and
// rollup30mWindowServes.
func canUseEventRollup30m(req *insightsv1.QueryRequest, now time.Time) bool {
	return eventRollupSpec(req.GetSpec()) && rollup30mWindowServes(req, now)
}

// rollup30mWindowServes reports whether a 30-minute rollup serves a trends or
// segmentation request's window, granularity and zone, whatever it measures:
//   - the granularity is an hour or coarser;
//   - the window holds a whole bucket (splitRollup30m); its partial buckets
//     are read from events;
//   - every offset the zone takes over the window is a multiple of 30 minutes, and
//     every change of offset falls on a bucket boundary, so each of its local
//     hours and midnights is one. Asia/Kathmandu (+5:45) and Pacific/Chatham
//     (+12:45) go raw, and so does America/St_Johns before 2011, which changed
//     offset at 00:01 local.
func rollup30mWindowServes(req *insightsv1.QueryRequest, now time.Time) bool {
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
	if _, ok := splitRollup30m(req.GetTimeRange(), now); !ok {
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

// rollup30mSplit is a window cut at the 30-minute grid: the whole buckets
// [bodyFrom, bodyTo), which the table serves, and the partial buckets at its
// ends, which are read from events.
type rollup30mSplit struct {
	bodyFrom, bodyTo time.Time
	// edges are the partial buckets: [from, bodyFrom) when from is off the grid,
	// and [bodyTo, to) when a past to is.
	edges []timeSpan
}

// timeSpan is the instants [from, to).
type timeSpan struct{ from, to time.Time }

// splitRollup30m cuts tr at the 30-minute grid, and reports false when no whole
// bucket lies inside it, leaving nothing for the table to serve. A to at or
// after now less rollup30mLiveSlack is live: it counts as the boundary at or
// after it, so there is no edge there. The table then also counts what lies
// between to and that boundary: events of the request's flight time, and any
// dated ahead of the clock (device clock skew puts some there). Raw stops at to.
// A closed end (closedEnd) is never live, so its window reads alike at any now.
func splitRollup30m(tr *commonv1.TimeRange, now time.Time) (rollup30mSplit, bool) {
	from := tr.GetFrom().AsTime().UTC()
	to := tr.GetTo().AsTime().UTC()
	s := rollup30mSplit{bodyFrom: ceil30m(from), bodyTo: to.Truncate(rollup30mGrain)}
	if !s.bodyTo.Equal(to) && !closedEnd(to) && !to.Before(now.Add(-rollup30mLiveSlack)) {
		s.bodyTo = ceil30m(to)
	}
	if !s.bodyFrom.Before(s.bodyTo) {
		return rollup30mSplit{}, false
	}
	if from.Before(s.bodyFrom) {
		s.edges = append(s.edges, timeSpan{from, s.bodyFrom})
	}
	if s.bodyTo.Before(to) {
		s.edges = append(s.edges, timeSpan{s.bodyTo, to})
	}
	return s, true
}

// closedEnd reports whether to is one millisecond before a whole minute, where
// the app ends a closed preset or a custom range: 23:59:59.999 in the browser's
// zone. A live to is the browser's clock, which lands there once in 60,000
// requests, and its last bucket is then read from events, which is still exact.
func closedEnd(to time.Time) bool {
	end := to.Add(time.Millisecond)
	return end.Equal(end.Truncate(time.Minute))
}

// normalizeInclusiveEnd returns req with a to one millisecond before a 30-minute
// UTC boundary moved onto it, and req itself otherwise. The app ends a closed
// preset (yesterday, last week) at 23:59:59.999 local, an inclusive end; as an
// exclusive one it drops the day's last millisecond and leaves the window off the
// grid. ExecuteQuery applies it with the 30-minute event rollup on, before
// routing (rollupChoice.queryWindow), so the raw and rollup paths read the same
// window. A comparison's to moves the same way, so a session stats
// comparison_total matches a query over that range.
func normalizeInclusiveEnd(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	to, moveTo := gridEnd(req.GetTimeRange())
	cto, moveCto := gridEnd(req.GetComparisonTimeRange())
	if !moveTo && !moveCto {
		return req
	}
	out := proto.CloneOf(req)
	if moveTo {
		out.GetTimeRange().SetTo(timestamppb.New(to))
	}
	if moveCto {
		out.GetComparisonTimeRange().SetTo(timestamppb.New(cto))
	}
	return out
}

// gridEnd returns the 30-minute UTC boundary one millisecond after tr's to, and
// whether there is one.
func gridEnd(tr *commonv1.TimeRange) (time.Time, bool) {
	if tr == nil {
		return time.Time{}, false
	}
	to := tr.GetTo().AsTime().UTC()
	end := to.Add(time.Millisecond)
	if to.Equal(to.Truncate(rollup30mGrain)) || !end.Equal(end.Truncate(rollup30mGrain)) {
		return time.Time{}, false
	}
	return end, true
}
