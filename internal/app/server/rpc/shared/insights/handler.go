package insights

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/guide"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1connect"
	"github.com/pug-sh/pug/internal/slogx"
)

type server struct {
	service  *coreinsights.Service
	executor *coreinsights.Executor
	baseURL  string
	insightsv1connect.UnimplementedInsightsServiceHandler
}

// NewServer links charts under dashboardBaseURL, PUG_DASHBOARD_BASE_URL; empty leaves them
// without a link.
func NewServer(service *coreinsights.Service, executor *coreinsights.Executor, dashboardBaseURL string) *server {
	if service == nil {
		panic("insights: service is nil")
	}
	if executor == nil {
		panic("insights: executor is nil")
	}
	return &server{
		service:  service,
		executor: executor,
		baseURL:  strings.TrimRight(dashboardBaseURL, "/"),
	}
}

// Query handles analytics queries for trends, segmentation, funnel, and retention insight types.
func (s *server) Query(
	ctx context.Context,
	req *connect.Request[insightsv1.QueryRequest],
) (*connect.Response[insightsv1.QueryResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := coreinsights.CheckSpecSize(req.Msg.GetSpec()); err != nil {
		return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, "invalid query parameters: "+err.Error())
	}

	// Bucketing timezone is server-authoritative: inject the project's stored
	// reporting_timezone, ignoring any client-supplied value, so day/week/month
	// buckets align to the project's calendar consistently for every viewer.
	req.Msg.SetTimezone(principal.Project.ReportingTimezone)

	resp, err := s.service.Query(ctx, principal.Project.ID, req.Msg, time.Now())
	if err != nil {
		return nil, rpc.InsightErr(err)
	}
	// Only here, since a stored answer goes to others too.
	if link := s.chartURL(ctx, principal, req.Msg); link != "" {
		resp.SetChartUrl(link)
	}

	return connect.NewResponse(resp), nil
}

// SegmentUsers returns a paginated list of distinct user IDs matching the given filters.
func (s *server) SegmentUsers(
	ctx context.Context,
	req *connect.Request[insightsv1.SegmentUsersRequest],
) (*connect.Response[insightsv1.SegmentUsersResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if err := coreinsights.CheckSpecSize(segmentSelection(req.Msg)); err != nil {
		return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, "invalid query parameters: "+err.Error())
	}

	sql, args, err := coreinsights.BuildSegmentUsersQuery(req.Msg, principal.Project.ID)
	if err != nil {
		slog.WarnContext(ctx, "failed to build segment users query", slogx.Error(err),
			slog.String("project_id", principal.Project.ID))
		return nil, apperr.Invalid(apperr.ReasonInvalidInsightQuery, "invalid query parameters: "+err.Error())
	}

	ids, err := s.executor.QueryStringColumn(ctx, principal.Project.ID, sql, args)
	if err != nil {
		return nil, rpc.InsightErr(err)
	}

	pageSize := req.Msg.GetPageSize()
	if pageSize == 0 {
		pageSize = coreinsights.DefaultPageSize
	}

	// Build next page token: set to last ID when page is full
	var nextPageToken string
	if int32(len(ids)) == pageSize {
		nextPageToken = ids[len(ids)-1]
	}

	resp := insightsv1.SegmentUsersResponse_builder{
		DistinctIds: ids,
	}.Build()
	if nextPageToken != "" {
		resp.SetNextPageToken(nextPageToken)
	}

	return connect.NewResponse(resp), nil
}

// segmentSelection is the request without its paging fields, so that every page
// of one selection measures the same, at any page size. page_token's max_len and
// page_size's lte bound them.
func segmentSelection(req *insightsv1.SegmentUsersRequest) *insightsv1.SegmentUsersRequest {
	selection := proto.CloneOf(req)
	selection.ClearPageToken()
	selection.ClearPageSize()
	return selection
}

func (s *server) GetFilterSchema(
	ctx context.Context,
	req *connect.Request[commonv1.GetFilterSchemaRequest],
) (*connect.Response[commonv1.GetFilterSchemaResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	schema, err := s.service.GetFilterSchema(ctx, projectID, req.Msg.GetEventKind(), req.Msg.GetAllowedTypes())
	if err != nil {
		return nil, rpc.InsightErr(err)
	}

	return connect.NewResponse(schema), nil
}

func (s *server) GetGuide(
	ctx context.Context,
	req *connect.Request[insightsv1.GetGuideRequest],
) (*connect.Response[insightsv1.GetGuideResponse], error) {
	if _, err := rpc.MustGetPrincipalWithProject(ctx); err != nil {
		return nil, err
	}
	return connect.NewResponse(insightsv1.GetGuideResponse_builder{
		Text: proto.String(guide.Text(req.Msg.GetInsightType())),
	}.Build()), nil
}

func (s *server) GetPropertyValues(
	ctx context.Context,
	req *connect.Request[insightsv1.GetPropertyValuesRequest],
) (*connect.Response[insightsv1.GetPropertyValuesResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	values, err := s.service.GetPropertyValues(ctx, projectID, req.Msg.GetPropertyKey(), req.Msg.GetEventKind(), req.Msg.GetSource())
	if err != nil {
		return nil, rpc.InsightErr(err)
	}

	return connect.NewResponse(insightsv1.GetPropertyValuesResponse_builder{Values: values}.Build()), nil
}
