// Package insightshares keeps a project's links to single charts from Insights, and opens one for whoever has it. Only a
// project's deletion writes to insight_shares beside it.
package insightshares

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/types/known/timestamppb"

	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/formula"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// MaxPerProject is the most links to charts that a project has.
const MaxPerProject = 100

var (
	ErrNotFound = errors.New("insight share not found")
	// ErrLimit is a create in a project that has MaxPerProject links.
	ErrLimit = errors.New("project has all the links to charts it can have")
	// ErrDatesFixed is a question about other dates, or by another granularity, to a link that keeps its own.
	ErrDatesFixed = errors.New("the link keeps its own dates")
)

// InvalidChartError is a chart that can't have a link. Message says why, for whoever sent it.
type InvalidChartError struct{ Message string }

func (e *InvalidChartError) Error() string { return "invalid chart for a link: " + e.Message }

func invalid(format string, args ...any) error {
	return &InvalidChartError{Message: fmt.Sprintf(format, args...)}
}

// Service keeps the links of projects.
type Service struct {
	pg     *pgxpool.Pool
	reads  *dbread.Queries
	writes *dbwrite.Queries
}

// NewService reads from the primary too: a deleted link, a new password and a switch turned off count from the next
// question on, whatever a replica still has.
func NewService(pg *pgxpool.Pool) *Service {
	return &Service{pg: pg, reads: dbread.New(pg), writes: dbwrite.New(pg)}
}

// List returns the project's links, newest first.
func (s *Service) List(ctx context.Context, projectID string) ([]*insightsharesv1.InsightShare, error) {
	rows, err := s.reads.ListInsightShares(ctx, projectID)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("list the chart links of project %s: %w", projectID, err))
	}
	out := make([]*insightsharesv1.InsightShare, len(rows))
	for i, row := range rows {
		out[i] = decode(ctx, row.InsightShare, row.CreatorDisplayName)
	}
	return out, nil
}

// Create makes customerID's link to a chart, whose dates are those of timezone, the project's. It returns an
// InvalidChartError for a chart that can't have one and ErrLimit when the project has MaxPerProject links.
func (s *Service) Create(ctx context.Context, projectID, timezone, customerID string, req *insightsharesv1.CreateRequest, now time.Time) (*insightsharesv1.InsightShare, error) {
	params, err := encode(req)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("encode a chart link: %w", err))
	}
	// The query as it is stored, which a sunburst makes larger than it was sent.
	spec, err := coredashboards.MapToSpecMessage(params.InsightQuery)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("read back a chart link's query: %w", err))
	}
	loc := coredashboards.ReportingLocation(ctx, projectID, timezone)
	own, ok := ownDates(ctx, spec, params.RollingRange, params.RangeFrom, params.RangeTo, now, loc)
	if !ok {
		return nil, invalid("rolling_range %s has no dates", params.RollingRange.String)
	}
	if err := check(spec, req.GetGranularity(), own, timezone); err != nil {
		return nil, err
	}

	params.ID = xid.New().String()
	params.ProjectID = projectID
	params.CreatedBy = postgres.NewText(customerID)
	if params.ShareToken, err = sharelinks.NewToken(); err != nil {
		return nil, broken(ctx, fmt.Errorf("make a chart link's token: %w", err))
	}
	hash, err := sharelinks.HashPassword(req.GetPassword())
	if err != nil {
		return nil, broken(ctx, err)
	}
	params.PasswordHash = postgres.NewOptionalText(hash)

	var share *insightsharesv1.InsightShare
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		reads, writes := s.reads.WithTx(tx), s.writes.WithTx(tx)
		if err := writes.LockProjectForInsightShares(ctx, projectID); err != nil {
			return err
		}
		n, err := reads.CountInsightShares(ctx, projectID)
		if err != nil {
			return err
		}
		if n >= MaxPerProject {
			return ErrLimit
		}
		if err := writes.CreateInsightShare(ctx, params); err != nil {
			return err
		}
		share, err = one(ctx, reads, projectID, params.ID)
		return err
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, ErrLimit):
		return nil, err
	case errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UntranslatableCharacter:
		// jsonb can't hold a NUL, which event data can carry into a filter's value.
		return nil, invalid("the chart holds a NUL character, which can't be stored; take it out of the filter that has it")
	case err != nil:
		return nil, broken(ctx, fmt.Errorf("make a chart link in project %s: %w", projectID, err))
	}
	return share, nil
}

// Update changes what the request has of a link. It returns ErrNotFound when the project has no such link.
func (s *Service) Update(ctx context.Context, projectID string, req *insightsharesv1.UpdateRequest) (*insightsharesv1.InsightShare, error) {
	params := dbwrite.UpdateInsightShareParams{ProjectID: projectID, ID: req.GetId()}
	if req.HasDisplayName() {
		params.DisplayName = postgres.NewText(strings.TrimSpace(req.GetDisplayName()))
	}
	if req.HasAllowDateChanges() {
		params.AllowDateChanges = pgtype.Bool{Bool: req.GetAllowDateChanges(), Valid: true}
	}
	if req.HasPassword() {
		hash, err := sharelinks.HashPassword(req.GetPassword())
		if err != nil {
			return nil, broken(ctx, err)
		}
		params.PasswordHash = postgres.NewText(hash) // an empty one takes the password away
	}
	updated, err := s.writes.UpdateInsightShare(ctx, params)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("update chart link %s: %w", req.GetId(), err))
	}
	if updated == 0 {
		return nil, ErrNotFound
	}
	share, err := one(ctx, s.reads, projectID, req.GetId())
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, broken(ctx, err)
	}
	return share, err
}

// Delete ends a link. It returns ErrNotFound when the project has no such link.
func (s *Service) Delete(ctx context.Context, projectID, id string) error {
	deleted, err := s.writes.DeleteInsightShare(ctx, dbwrite.DeleteInsightShareParams{ProjectID: projectID, ID: id})
	if err != nil {
		return broken(ctx, fmt.Errorf("delete chart link %s: %w", id, err))
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

func one(ctx context.Context, reads *dbread.Queries, projectID, id string) (*insightsharesv1.InsightShare, error) {
	row, err := reads.GetInsightShare(ctx, dbread.GetInsightShareParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read chart link %s: %w", id, err)
	}
	return decode(ctx, row.InsightShare, row.CreatorDisplayName), nil
}

// check refuses a chart that can't have a link: one that can't be drawn over the link's own dates, one that lists people,
// and one with a formula that reads a hidden event, because the page works formulas out by itself and would need the
// numbers that somebody has hidden.
func check(spec *insightsv1.InsightQuerySpec, granularity insightsv1.Granularity, own dates, timezone string) error {
	if err := coreinsights.CheckSpecSize(spec); err != nil {
		if tooLarge, ok := errors.AsType[*coreinsights.InvalidQueryError](err); ok {
			return &InvalidChartError{Message: tooLarge.Message}
		}
		return err
	}
	if coredashboards.ListsPeople(spec) {
		return invalid("the chart lists people, so it can't have a link")
	}
	for _, f := range spec.GetFormulas() {
		rows, err := formula.Reads(f.GetExpression(), len(spec.GetEvents()))
		if err != nil {
			return invalid("formula %q: %v", f.GetExpression(), err)
		}
		for _, row := range rows {
			if spec.GetEvents()[row].GetHidden() {
				return invalid("formula %q reads event %c, which is hidden, and its numbers would go along; show the event or take out the formula", f.GetExpression(), 'A'+row)
			}
		}
	}
	if !own.from.Before(own.to) {
		return invalid("the link's dates start and end within the same microsecond")
	}
	granularity = own.fitted(spec, granularity)
	query := coredashboards.TileQuery(spec, own.drawn(spec, granularity), granularity, timezone)
	if err := protovalidate.Validate(query, protovalidate.WithFailFast()); err != nil {
		return invalid("the chart doesn't fit the link's dates: %v", err)
	}
	return nil
}

// encode is a new link's row but for what the server decides: its ids, its token, its author and its password's hash.
func encode(req *insightsharesv1.CreateRequest) (dbwrite.CreateInsightShareParams, error) {
	chart, err := coredashboards.TilePayload{
		Content:       coredashboards.InsightTile{Spec: req.GetInsight().GetSpec()},
		ViewMode:      req.GetViewMode(),
		Visualization: req.GetVisualization(),
	}.Encode()
	if err != nil {
		return dbwrite.CreateInsightShareParams{}, err
	}
	params := dbwrite.CreateInsightShareParams{
		DisplayName:      strings.TrimSpace(req.GetDisplayName()),
		InsightQuery:     chart.InsightQuery,
		ViewMode:         chart.ViewMode,
		Visualization:    chart.Visualization,
		Granularity:      req.GetGranularity().String(),
		AllowDateChanges: req.GetAllowDateChanges(),
	}
	if req.HasRollingRange() {
		params.RollingRange = postgres.NewText(req.GetRollingRange().String())
	} else {
		// To the microsecond, as the columns keep them.
		params.RangeFrom = postgres.NewTimestamptz(req.GetTimeRange().GetFrom().AsTime().Truncate(time.Microsecond))
		params.RangeTo = postgres.NewTimestamptz(req.GetTimeRange().GetTo().AsTime().Truncate(time.Microsecond))
	}
	return params, nil
}

// decode leaves out a chart or a range that this version can't read, so that one link from a later one doesn't take the
// list with it.
func decode(ctx context.Context, row dbread.InsightShare, creator string) *insightsharesv1.InsightShare {
	share := insightsharesv1.InsightShare_builder{
		Id:                 &row.ID,
		DisplayName:        &row.DisplayName,
		ViewMode:           coredashboards.TileViewModeToRPC(ctx, coredashboards.TileKindInsight, row.ViewMode).Enum(),
		Granularity:        coredashboards.DashboardGranularityFromDB(ctx, row.Granularity).Enum(),
		AllowDateChanges:   &row.AllowDateChanges,
		ShareId:            &row.ShareToken,
		HasPassword:        &row.PasswordHash.Valid,
		CreatorDisplayName: &creator,
		CreateTime:         timestamppb.New(row.CreateTime.Time),
		UpdateTime:         timestamppb.New(row.UpdateTime.Time),
	}.Build()
	if name := rollingRange(ctx, row.RollingRange); name != commonv1.RollingRange_ROLLING_RANGE_UNSPECIFIED {
		share.SetRollingRange(name)
	} else if !row.RollingRange.Valid {
		share.SetTimeRange(commonv1.TimeRange_builder{
			From: timestamppb.New(row.RangeFrom.Time),
			To:   timestamppb.New(row.RangeTo.Time),
		}.Build())
	}
	spec, err := coredashboards.MapToSpecMessage(row.InsightQuery)
	var visualization dashboardsv1.VisualizationOptions
	if err == nil {
		err = coredashboards.MapStoredMessage(ctx, "insight_shares.visualization", row.Visualization, &visualization)
	}
	if err != nil {
		coredashboards.LogUnreadableTileOnce(ctx, row.ID, row.InsightQuery, err)
		return share
	}
	share.SetInsight(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build())
	if len(row.Visualization) > 0 {
		share.SetVisualization(&visualization)
	}
	return share
}

// rollingRange is the range that a column names: unspecified for none, and for one that only a later version knows.
func rollingRange(ctx context.Context, stored pgtype.Text) commonv1.RollingRange {
	name, ok := commonv1.RollingRange_value[stored.String]
	if stored.Valid && !ok {
		coredashboards.LogUnknownEnumOnce(ctx, "RollingRange", "insight_shares.rolling_range", stored.String)
	}
	return commonv1.RollingRange(name)
}

// broken logs and records an error that isn't the caller's to change, and returns it.
func broken(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "chart links failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
