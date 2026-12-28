package insights

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// rollup30mTable is the 30-minute UTC rollup (migration 018), which migration
// 019 builds (package rollup30m).
const rollup30mTable = rollup30m.Table

// Config is how a process reads insights. `pug cron tiles` stores answers the server
// hands out, and `pug cron weekly` counts as its charts do, so all three take it.
type Config struct {
	// Serves rollup-eligible insights from the 30-minute rollup instead of the
	// daily one, once migration 019 has built it; until then the process warns and
	// keeps to the daily one.
	Rollup30mEnabled bool `env:"PUG_ROLLUP_30M_ENABLED,default=false"`
	// MaxMemoryUsage is the most memory one insight query may use, in bytes. 0 means
	// defaultMaxMemory: envconfig decodes a set but empty variable to 0, and that must not lift
	// the limit.
	MaxMemoryUsage uint64 `env:"PUG_INSIGHTS_MAX_MEMORY_USAGE"`
}

// Rollup30mUsable reports whether insights may read the 30-minute rollup: the
// setting is on and a build has finished. Migration 019 builds it, so it is
// missing only before `pug migrate` has run 019, or while a build runs or after
// one was cut off; rollup reads would then chart partial numbers or nothing. The
// process warns and routes as with the setting off, until a restart after a build
// finishes.
func Rollup30mUsable(ctx context.Context, conn driver.Conn, cfg Config) bool {
	if !cfg.Rollup30mEnabled {
		return false
	}
	ok, err := Rollup30mBuilt(ctx, conn)
	if err != nil {
		slog.ErrorContext(ctx, "cannot tell whether the 30-minute rollup is built; serving insights without it", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return false
	}
	if !ok {
		slog.WarnContext(ctx, "PUG_ROLLUP_30M_ENABLED is on but the 30-minute rollup is not built; serving insights without it until a restart after pug migrate builds it")
	}
	return ok
}

// Rollup30mBuilt reports whether the 30-minute rollup is built in conn's
// database: whether a build, migration 019's or `pug clickhouse rebuild-rollup`'s,
// has finished. One still running or cut off part way doesn't count.
func Rollup30mBuilt(ctx context.Context, conn driver.Conn) (bool, error) {
	query, args, err := rollup30m.BuiltQuery().Build()
	if err != nil {
		return false, err
	}
	var n uint64
	if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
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

// queryWindow returns req as the routers read it: with the 30-minute event
// rollup on, its to moved onto the grid (normalizeInclusiveEnd), and otherwise
// as sent, the window every path reads with the setting off.
func (c rollupChoice) queryWindow(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	if c == use30mRollup {
		return normalizeInclusiveEnd(req)
	}
	return req
}

// eventRollupFor returns the rollup serving a trends or segmentation request,
// and false when it goes to raw events.
func eventRollupFor(req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (rollupSource, bool) {
	if choice == use30mRollup {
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
// segmentation request. Beyond the spec checks every rollup makes:
//   - the granularity is an hour or coarser;
//   - the window holds a whole bucket (splitRollup30m); its partial buckets
//     are read from events;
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
	if !eventRollupSpec(req.GetSpec()) {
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
func splitRollup30m(tr *commonv1.TimeRange, now time.Time) (rollup30mSplit, bool) {
	from := tr.GetFrom().AsTime().UTC()
	to := tr.GetTo().AsTime().UTC()
	s := rollup30mSplit{bodyFrom: ceil30m(from), bodyTo: to.Truncate(rollup30mGrain)}
	if !s.bodyTo.Equal(to) && !to.Before(now.Add(-rollup30mLiveSlack)) {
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

// normalizeInclusiveEnd returns req with a to one millisecond before a 30-minute
// UTC boundary moved onto it, and req itself otherwise. The app ends a closed
// preset (yesterday, last week) at 23:59:59.999 local, an inclusive end; as an
// exclusive one it drops the day's last millisecond and leaves the window off the
// grid. ExecuteQuery applies it with the 30-minute rollup on, before routing, so
// the raw and rollup paths read the same window. A comparison's to moves the
// same way, so a session stats comparison_total matches a query over that range.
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
