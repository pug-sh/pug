package insightshares

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/rollingrange"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/tzx"
)

// Opened is a link's chart, for somebody who is in.
type Opened struct {
	// Dashboard has the chart as its only tile, and as its default granularity the one that Query takes when nobody asks
	// for another.
	Dashboard         coredashboards.DashboardWithTiles
	ReportingTimezone string
	AllowDateChanges  bool
	// The link's own dates as they were picked, and their name if they move along. Nil and unspecified when this version
	// can't read them, and then it can't draw the chart either.
	TimeRange    *commonv1.TimeRange
	RollingRange commonv1.RollingRange

	spec        *insightsv1.InsightQuerySpec
	granularity insightsv1.Granularity
	own         dates
}

// SharedLink is the link that a token belongs to, for whoever checks its password. It returns ErrNotFound for none.
func (s *Service) SharedLink(ctx context.Context, shareToken string) (sharelinks.Link, error) {
	row, err := s.byToken(ctx, shareToken)
	if err != nil {
		return sharelinks.Link{}, err
	}
	return linkOf(row.InsightShare), nil
}

// Open returns the chart of a link and its dates at now. It returns ErrNotFound for no link, and sharelinks.ErrLocked if
// the link has a password and the viewer isn't in.
func (s *Service) Open(ctx context.Context, shareToken string, viewer sharelinks.Viewer, now time.Time) (Opened, error) {
	row, err := s.byToken(ctx, shareToken)
	if err != nil {
		return Opened{}, err
	}
	share := row.InsightShare
	if err := viewer.Open(linkOf(share)); err != nil {
		return Opened{}, err
	}

	opened := Opened{
		ReportingTimezone: row.ReportingTimezone,
		AllowDateChanges:  share.AllowDateChanges,
		granularity:       coredashboards.DashboardGranularityFromDB(ctx, share.Granularity),
	}
	tile := dbread.DashboardTile{
		ID:            share.ID,
		DashboardID:   share.ID,
		Kind:          int16(coredashboards.TileKindInsight),
		DisplayName:   share.DisplayName,
		ViewMode:      share.ViewMode,
		Visualization: share.Visualization,
	}
	spec, err := coredashboards.MapToSpecMessage(share.InsightQuery)
	if err != nil {
		spec = nil // RenderDashboard logs it
	}
	loc := coredashboards.ReportingLocation(ctx, share.ProjectID, row.ReportingTimezone)
	if own, ok := ownDates(ctx, spec, share.RollingRange, share.RangeFrom, share.RangeTo, now, loc); ok {
		tile.InsightQuery = share.InsightQuery // without one, the tile says that it can't be shown
		opened.spec, opened.own = spec, own
		opened.RollingRange = rollingRange(ctx, share.RollingRange)
		opened.TimeRange = commonv1.TimeRange_builder{From: timestamppb.New(own.from), To: timestamppb.New(own.to)}.Build()
		opened.granularity = own.fitted(spec, opened.granularity)
	}
	opened.Dashboard = coredashboards.DashboardWithTiles{
		Dashboard: dbread.Dashboard{
			ID:                 share.ID,
			ProjectID:          share.ProjectID,
			DisplayName:        share.DisplayName,
			DefaultGranularity: opened.granularity.String(),
		},
		Tiles: []dbread.DashboardTile{tile},
	}
	return opened, nil
}

// Query is what to ask the chart for: other dates or another granularity when somebody wants them, and else the link's
// own. It returns ErrDatesFixed when they want any and the link doesn't let them, even if they are what it has anyway.
func (o Opened) Query(timeRange *commonv1.TimeRange, granularity insightsv1.Granularity) (coredashboards.DashboardQueryOverrides, error) {
	const unasked = insightsv1.Granularity_GRANULARITY_UNSPECIFIED
	if !o.AllowDateChanges && (timeRange != nil || granularity != unasked) {
		return coredashboards.DashboardQueryOverrides{}, ErrDatesFixed
	}
	if granularity == unasked {
		granularity = o.granularity
	}
	overrides := coredashboards.DashboardQueryOverrides{TimeRange: timeRange, Granularity: granularity, Timezone: o.ReportingTimezone}
	if timeRange == nil && o.TimeRange != nil {
		overrides.TimeRange, overrides.Now = o.own.drawn(o.spec, granularity), o.own.now
	}
	return overrides, nil
}

// byToken finds a link by the secret in its address, which goes into no log.
func (s *Service) byToken(ctx context.Context, shareToken string) (dbread.GetInsightShareByTokenRow, error) {
	row, err := s.reads.GetInsightShareByToken(ctx, shareToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return dbread.GetInsightShareByTokenRow{}, ErrNotFound
	}
	if err != nil {
		return dbread.GetInsightShareByTokenRow{}, broken(ctx, fmt.Errorf("find a chart link by its token: %w", err))
	}
	telemetry.SetTenant(ctx, "", row.InsightShare.ProjectID)
	return row, nil
}

func linkOf(share dbread.InsightShare) sharelinks.Link {
	return sharelinks.Link{Token: share.ShareToken, PasswordHash: share.PasswordHash.String}
}

// dates are a link's own as they were picked, and what counts as now for a question about them.
type dates struct {
	from, to, now time.Time
	loc           *time.Location
}

// ownDates returns the dates that a link's columns have at now for its chart, and false for a range that this version
// doesn't know.
func ownDates(ctx context.Context, spec *insightsv1.InsightQuerySpec, rolling pgtype.Text, from, to pgtype.Timestamptz, now time.Time, loc *time.Location) (dates, bool) {
	if !rolling.Valid {
		return dates{from: from.Time, to: to.Time, now: now, loc: loc}, true
	}
	start, end, ok := rollingrange.Dates(rollingRange(ctx, rolling), now, loc)
	if !ok {
		return dates{}, false
	}
	// A range that moves along can grow longer than the chart can have, as a year does with a 29 February in it. It then
	// starts at the first day that fits.
	for y, m, d := start.In(loc).Date(); atMost365Days(spec) && !rollingrange.Fits(insightsv1.Granularity_GRANULARITY_DAY, start, end); d++ {
		start = tzx.DayStart(loc, y, m, d+1)
	}
	// A range that ends now ends at the start of the minute. Now is that too, or the daily rollup would take the range for
	// one that is over, and leave it to the raw events.
	asked := now.Truncate(time.Minute)
	if end.After(asked) {
		asked = end
	}
	return dates{from: start, to: end, now: asked, loc: loc}, true
}

// fitted is the granularity that Insights draws a chart with over these dates when somebody picks picked.
func (d dates) fitted(spec *insightsv1.InsightQuerySpec, picked insightsv1.Granularity) insightsv1.Granularity {
	const day = insightsv1.Granularity_GRANULARITY_DAY
	if hasNoBars(spec) {
		return rollingrange.Fit(day, d.from, d.to)
	}
	picked = rollingrange.Fit(picked, d.from, d.to)
	if !goesBy(spec, picked) && rollingrange.Fits(day, d.from, d.to) {
		return day
	}
	return picked
}

// drawn is the range to ask a chart for by granularity: these dates, from the start of the first bar on.
func (d dates) drawn(spec *insightsv1.InsightQuerySpec, granularity insightsv1.Granularity) *commonv1.TimeRange {
	if hasNoBars(spec) {
		granularity = insightsv1.Granularity_GRANULARITY_DAY
		if rollingrange.Fits(insightsv1.Granularity_GRANULARITY_HOUR, d.from, d.to) {
			granularity = insightsv1.Granularity_GRANULARITY_HOUR
		}
	}
	return commonv1.TimeRange_builder{
		From: timestamppb.New(rollingrange.FirstBar(granularity, d.from, d.to, d.loc)),
		To:   timestamppb.New(d.to),
	}.Build()
}

// hasNoBars reports whether a chart has no bars over time. A request for one names a granularity all the same.
func hasNoBars(spec *insightsv1.InsightQuerySpec) bool {
	kind := spec.GetInsightType()
	return kind == insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN || kind == insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR
}

// atMost365Days reports whether a chart can't have a longer range by any granularity, as QueryRequest has it.
func atMost365Days(spec *insightsv1.InsightQuerySpec) bool {
	return spec.GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR ||
		!goesBy(spec, insightsv1.Granularity_GRANULARITY_WEEK)
}

// goesBy reports whether QueryRequest takes a chart by granularity. New and lost needs whole days, and so do the columns of a
// retention, if they are 24-hour days or ranges of days.
func goesBy(spec *insightsv1.InsightQuerySpec, granularity insightsv1.Granularity) bool {
	switch {
	case granularity == insightsv1.Granularity_GRANULARITY_DAY:
		return true
	case len(spec.GetRetentionDayRanges()) > 0, spec.GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST:
		return granularity == insightsv1.Granularity_GRANULARITY_WEEK || granularity == insightsv1.Granularity_GRANULARITY_MONTH
	default:
		return !spec.GetRetentionRollingDays()
	}
}
