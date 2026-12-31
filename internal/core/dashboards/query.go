package dashboards

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"buf.build/go/protovalidate"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/durationpb"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	"github.com/pug-sh/pug/internal/core/savedevents"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const maxConcurrentDashboardTileQueries = 8

// DashboardQueryOverrides carries optional view-time overrides of the dashboard
// default window. Both are validated at the RPC boundary before reaching here, and
// both use their zero value to mean "no override" (resolveEffectiveWindow then
// falls back to the dashboard default).
type DashboardQueryOverrides struct {
	TimeRange   *commonv1.TimeRange    // nil = no override
	Granularity insightsv1.Granularity // GRANULARITY_UNSPECIFIED (zero) = no override
	// Timezone is an IANA name aligning day/week/month bucket boundaries and the
	// resolved default-preset window to the project's calendar. Empty names no zone:
	// the window aligns to UTC and buckets follow the ClickHouse server's zone. Every
	// caller passes the project's stored reporting_timezone (server-injected, not a
	// client request field), which was validated at write time (Coerce on create,
	// Validate on UpdateMeta); the insights executor re-validates it per tile before use.
	Timezone string
	// MaxAge is how old a tile's answer may be, as in QueryRequest; nil runs every tile. Only
	// a public link sends one, always, and anyone can reload that, so an answer that isn't old
	// yet is used whatever it says.
	MaxAge *durationpb.Duration
	// Now is what counts as now, the clock if it is zero. A link to one chart whose dates move along ends
	// its TimeRange there (insightshares).
	Now time.Time
	// SignedIn is set for someone signed in to the project. Anyone else has only a link, and gets no
	// chart that lists people, nor what maskTile takes out.
	SignedIn bool
}

// RenderedTile is a tile plus, for insight tiles, its query outcome.
//
// Invariant, upheld by renderInsightTile (the sole producer): for an insight tile
// exactly one of Result / ErrorMessage is set, and Result is non-nil whenever
// ErrorMessage == ""; markdown tiles carry neither. ErrorReason is ErrorMessage's
// reason code, set whenever that is. RenderedDashboardToRPC depends
// on this (it checks ErrorMessage before Result), and renderInsightTile's
// result == nil guard prevents an outcome-less insight tile. The proto RenderedTile
// models this as a oneof, but that is not validated outbound, so this Go-side
// discipline is the actual enforcement.
type RenderedTile struct {
	Tile         dbread.DashboardTile
	Result       *insightsv1.QueryResponse
	ErrorMessage string
	ErrorReason  commonerrorsv1.ErrorReason
}

// RenderedDashboard is a dashboard row plus its tiles rendered in dashboard order.
type RenderedDashboard struct {
	Dashboard dbread.Dashboard
	Tiles     []RenderedTile
	SignedIn  bool // as in DashboardQueryOverrides
}

// RenderDashboard executes every insight tile against the dashboard's effective
// window (request override, else dashboard default), resolved once, and returns all
// tiles in dashboard order with markdown included. A per-tile query/validation
// failure populates that tile's ErrorMessage without failing the call. The only
// error returned is a request-level context cancellation/deadline: a tile
// goroutine returns it so the errgroup cancels the siblings and Wait surfaces it
// for the handler to map to the right status (rather than a 200 of "failed"
// tiles).
func RenderDashboard(
	ctx context.Context,
	insights *coreinsights.Service,
	dashboard DashboardWithTiles,
	overrides DashboardQueryOverrides,
) (RenderedDashboard, error) {
	ctx = coreinsights.StopInTime(ctx) // the tiles that are done still go out
	now := overrides.Now
	if now.IsZero() {
		now = time.Now()
	}
	if overrides.TimeRange == nil {
		// The default window ends at the start of the minute: ClickHouse's query cache
		// answers only a repeat of the same query, so views within the minute share one
		// answer. The tiles get the same now, because the daily rollup serves a live
		// window only if its end isn't before now. A picked range keeps the exact clock,
		// or one that ended within the minute would pass for live.
		now = now.Truncate(time.Minute)
	}
	timeRange, granularity := resolveEffectiveWindow(ctx, dashboard.Dashboard, overrides, now)
	maxAge := overrides.MaxAge
	if maxAge != nil {
		maxAge = durationpb.New(max(maxAge.AsDuration(), tilecache.OldAfter(granularity)))
	}

	rendered := make([]RenderedTile, len(dashboard.Tiles))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxConcurrentDashboardTileQueries)

	for i, tile := range dashboard.Tiles {
		rendered[i] = RenderedTile{Tile: tile}
		if TileKind(tile.Kind) != TileKindInsight {
			continue // markdown: structure only, no outcome
		}
		group.Go(func() (err error) {
			rendered[i], err = renderInsightTile(groupCtx, insights, dashboard.Dashboard.ProjectID, tile, timeRange, granularity, overrides.Timezone, maxAge, now, overrides.SignedIn)
			return err // context cancellation/deadline: cancel siblings, surface via Wait
		})
	}
	if err := group.Wait(); err != nil {
		return RenderedDashboard{}, err
	}

	return RenderedDashboard{Dashboard: dashboard.Dashboard, Tiles: rendered, SignedIn: overrides.SignedIn}, nil
}

// resolveEffectiveWindow picks the time range and granularity applied to every
// insight tile: request override wins, else the dashboard's stored default
// (normalized to LAST_30_DAYS / DAY when unset).
func resolveEffectiveWindow(ctx context.Context, dash dbread.Dashboard, overrides DashboardQueryOverrides, now time.Time) (*commonv1.TimeRange, insightsv1.Granularity) {
	timeRange := overrides.TimeRange
	if timeRange == nil {
		loc := ReportingLocation(ctx, dash.ProjectID, overrides.Timezone)
		preset := DashboardDefaultTimeRangePresetFromDB(ctx, dash.DefaultTimeRange)
		timeRange = ResolveDashboardTimeRangePreset(preset, nil, now, loc)
	}
	granularity := overrides.Granularity
	if granularity == insightsv1.Granularity_GRANULARITY_UNSPECIFIED {
		granularity = DashboardGranularityFromDB(ctx, dash.DefaultGranularity)
	}
	return timeRange, granularity
}

// ReportingLocation is the project's stored reporting_timezone, whose midnights its
// days start at. It was validated when it was written, so one that doesn't load is a
// corrupt or old value: that logs and records it, and returns UTC, rather than put the
// days on the wrong calendar without a word.
func ReportingLocation(ctx context.Context, projectID, timezone string) *time.Location {
	loc, err := tzx.Load(timezone)
	if err != nil {
		slog.WarnContext(ctx, "project's reporting_timezone failed to load; its days start at midnight UTC",
			slog.String("project_id", projectID),
			slog.String("reporting_timezone", timezone),
			slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return time.UTC
	}
	return loc
}

// renderInsightTile assembles a QueryRequest from the tile's stored spec plus the
// effective window, re-validates it (so the per-granularity range caps apply per
// tile), and executes it. Returns the tile with its result, or with a client-safe
// message and its reason on a per-tile failure. A non-nil error is returned only
// for a request-level context cancellation/deadline, which the caller propagates
// instead of masking as a per-tile failure.
func renderInsightTile(
	ctx context.Context,
	insights *coreinsights.Service,
	projectID string,
	tile dbread.DashboardTile,
	timeRange *commonv1.TimeRange,
	granularity insightsv1.Granularity,
	timezone string,
	maxAge *durationpb.Duration,
	now time.Time,
	signedIn bool,
) (RenderedTile, error) {
	failed := func(reason commonerrorsv1.ErrorReason, message string) RenderedTile {
		return RenderedTile{Tile: tile, ErrorMessage: message, ErrorReason: reason}
	}
	const invalidQuery = commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY
	if len(tile.InsightQuery) == 0 {
		return failed(invalidQuery, unreadableMessage), nil // TileToRPC logs it
	}
	spec, err := MapToSpecMessage(tile.InsightQuery)
	if err != nil {
		LogUnreadableTileOnce(ctx, tile.ID, tile.InsightQuery, err)
		return failed(invalidQuery, unreadableMessage), nil
	}
	// Before anything can fail: a failed tile keeps its query.
	if !signedIn && ListsPeople(spec) {
		return withoutPeople(tile), nil
	}
	if err := coreinsights.CheckSpecSize(spec); err != nil {
		slog.WarnContext(ctx, "dashboard tile query invalid",
			slog.String("tile_id", tile.ID), slogx.Error(err))
		return failed(invalidQuery, "invalid query parameters: "+err.Error()), nil
	}

	assembled := TileQuery(spec, timeRange, granularity, timezone)
	assembled.SetMaxAge(maxAge)
	if err := protovalidate.Validate(assembled, protovalidate.WithFailFast()); err != nil {
		slog.WarnContext(ctx, "dashboard tile query invalid",
			slog.String("tile_id", tile.ID), slogx.Error(err))
		return failed(invalidQuery, "invalid query parameters: "+err.Error()), nil
	}

	result, err := insights.Query(ctx, projectID, assembled, now)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return RenderedTile{}, err // request lifecycle, not a tile fault; propagate
		}
		if invalid, ok := errors.AsType[*coreinsights.InvalidQueryError](err); ok {
			return failed(invalidQuery, "invalid query parameters: "+invalid.Message), nil
		}
		if limit, ok := errors.AsType[*coreinsights.LimitError](err); ok {
			return failed(limit.Reason, limit.Message), nil
		}
		if missing, ok := errors.AsType[*savedevents.MissingError](err); ok {
			return failed(missing.Reason, missing.Message), nil
		}
		return failed(commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL, "query failed"), nil
	}
	if result == nil {
		// Query returning (nil, nil) would violate the rendered_tile
		// "insight requires outcome" invariant (the response oneof is not
		// validated outbound). Guard so a future regression can't emit an
		// outcome-less insight tile.
		return failed(commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL, "query failed"), nil
	}
	return RenderedTile{Tile: tile, Result: result}, nil
}

// TileQuery is the request an insight tile runs as on its dashboard. New and lost needs whole days, so on a dashboard by the
// hour or minute it runs by day.
func TileQuery(spec *insightsv1.InsightQuerySpec, timeRange *commonv1.TimeRange, granularity insightsv1.Granularity, timezone string) *insightsv1.QueryRequest {
	if spec.GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST &&
		(granularity == insightsv1.Granularity_GRANULARITY_HOUR || granularity == insightsv1.Granularity_GRANULARITY_MINUTE) {
		granularity = insightsv1.Granularity_GRANULARITY_DAY
	}
	return insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   timeRange,
		Granularity: granularity.Enum(),
		Timezone:    &timezone,
	}.Build()
}
