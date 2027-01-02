package activity

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/events"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type server struct {
	activityv1connect.UnimplementedActivityServiceHandler
	eventsReader    *events.Reader
	insightsService *coreinsights.Service
	profilesRead    *dbread.Queries
}

func NewServer(ch driver.Conn, insightsService *coreinsights.Service, profilesRead *dbread.Queries) *server {
	return &server{
		eventsReader:    events.NewReader(ch),
		insightsService: insightsService,
		profilesRead:    profilesRead,
	}
}

func (s *server) GetActivityFeed(
	ctx context.Context,
	req *connect.Request[activityv1.GetActivityFeedRequest],
) (*connect.Response[activityv1.GetActivityFeedResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	params := events.ActivityFeedParams{
		ProjectID:       principal.Project.ID,
		DistinctID:      req.Msg.GetDistinctId(),
		SessionID:       req.Msg.GetSessionId(),
		TimeRange:       req.Msg.GetTimeRange(),
		PropertyFilters: req.Msg.GetPropertyFilters(),
		EventFilters:    req.Msg.GetEvents(),
		PageSize:        req.Msg.GetPageSize(),
		IncludeBots:     req.Msg.GetIncludeBots(),
	}

	if req.Msg.GetPageToken() != "" {
		cursor, err := events.DecodeEventCursor(req.Msg.GetPageToken())
		if err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
		params.PageToken = cursor
	}

	evts, nextCursor, err := s.eventsReader.GetActivityFeed(ctx, params)
	if err != nil {
		if errors.Is(err, events.ErrPageTokenSortMismatch) {
			return nil, pageTokenSortMismatch()
		}
		if errors.Is(err, events.ErrInvalidFilter) {
			slog.WarnContext(ctx, "invalid filter in activity feed request",
				slogx.Error(err),
				slog.String("project_id", principal.Project.ID))
			return nil, apperr.Invalid(apperr.ReasonInvalidActivityFilter, "invalid filter parameters")
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	protoEvents, err := eventsToProto(ctx, evts, principal.Project.ID)
	if err != nil {
		return nil, err
	}

	resp := activityv1.GetActivityFeedResponse_builder{
		Events: protoEvents,
	}.Build()
	if nextCursor != nil {
		token, err := nextCursor.Encode()
		if err != nil {
			slog.ErrorContext(ctx, "failed to encode pagination cursor", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		resp.SetNextPageToken(token)
	}

	return connect.NewResponse(resp), nil
}

func (s *server) GetEventExplorer(
	ctx context.Context,
	req *connect.Request[activityv1.GetEventExplorerRequest],
) (*connect.Response[activityv1.GetEventExplorerResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	params := events.EventExplorerParams{
		ProjectID:       principal.Project.ID,
		DistinctID:      req.Msg.GetDistinctId(),
		SessionID:       req.Msg.GetSessionId(),
		TimeRange:       req.Msg.GetTimeRange(),
		PropertyFilters: req.Msg.GetPropertyFilters(),
		EventFilters:    req.Msg.GetEvents(),
		PageSize:        req.Msg.GetPageSize(),
		IncludeBots:     req.Msg.GetIncludeBots(),
		ExcludePassive:  req.Msg.GetExcludePassive(),
		Order:           explorerOrder(req.Msg),
	}

	if req.Msg.GetPageToken() != "" {
		cursor, err := events.DecodeEventCursor(req.Msg.GetPageToken())
		if err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
		params.PageToken = cursor
	}

	evts, nextCursor, err := s.eventsReader.GetEventExplorer(ctx, params)
	if err != nil {
		if errors.Is(err, events.ErrPageTokenSortMismatch) {
			return nil, pageTokenSortMismatch()
		}
		if errors.Is(err, events.ErrInvalidFilter) {
			slog.WarnContext(ctx, "invalid filter in event explorer request",
				slogx.Error(err),
				slog.String("project_id", principal.Project.ID))
			return nil, apperr.Invalid(apperr.ReasonInvalidActivityFilter, "invalid filter parameters")
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	protoEvents, err := eventsToProto(ctx, evts, principal.Project.ID)
	if err != nil {
		return nil, err
	}

	resp := activityv1.GetEventExplorerResponse_builder{
		Events: protoEvents,
	}.Build()
	if nextCursor != nil {
		token, err := nextCursor.Encode()
		if err != nil {
			slog.ErrorContext(ctx, "failed to encode pagination cursor", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		resp.SetNextPageToken(token)
	}

	return connect.NewResponse(resp), nil
}

// eventsToProto converts internal Event structs to proto ActivityEvent messages.
func eventsToProto(ctx context.Context, evts []events.Event, projectID string) ([]*activityv1.ActivityEvent, error) {
	protoEvents := make([]*activityv1.ActivityEvent, len(evts))
	for i, e := range evts {
		autoProps, err := mapToStruct(e.AutoProperties)
		if err != nil {
			slog.ErrorContext(ctx, "failed to convert auto_properties",
				slogx.Error(err),
				slog.String("event_id", e.EventID),
				slog.String("distinct_id", e.DistinctID),
				slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		customProps, err := structpb.NewStruct(e.CustomProperties)
		if err != nil {
			slog.ErrorContext(ctx, "failed to convert custom_properties",
				slogx.Error(err),
				slog.String("event_id", e.EventID),
				slog.String("distinct_id", e.DistinctID),
				slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		protoEvents[i] = activityv1.ActivityEvent_builder{
			EventId:          proto.String(e.EventID),
			Kind:             proto.String(e.Kind),
			DistinctId:       proto.String(e.DistinctID),
			OccurTime:        timestamppb.New(e.OccurTime),
			SessionId:        proto.String(e.SessionID),
			AutoProperties:   autoProps,
			CustomProperties: customProps,
			Passive:          proto.Bool(e.Passive),
		}.Build()
	}
	return protoEvents, nil
}

func mapToStruct(m map[string]any) (*structpb.Struct, error) {
	fields := make(map[string]any, len(m))
	maps.Copy(fields, m)
	return structpb.NewStruct(fields)
}

func (s *server) GetActivityHeatmap(
	ctx context.Context,
	req *connect.Request[activityv1.GetActivityHeatmapRequest],
) (*connect.Response[activityv1.GetActivityHeatmapResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	tr := req.Msg.GetTimeRange()
	if tr == nil {
		now := time.Now().UTC()
		tr = commonv1.TimeRange_builder{
			From: timestamppb.New(now.AddDate(0, 0, -events.DefaultHeatmapDays)),
			To:   timestamppb.New(now),
		}.Build()
	}

	days, err := s.eventsReader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
		ProjectID:   principal.Project.ID,
		DistinctID:  req.Msg.GetDistinctId(),
		TimeRange:   tr,
		IncludeBots: req.Msg.GetIncludeBots(),
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	heatmapDays := make([]*activityv1.HeatmapDay, len(days))
	for i, d := range days {
		heatmapDays[i] = activityv1.HeatmapDay_builder{Date: proto.String(d.Date), Count: proto.Int64(d.Count)}.Build()
	}

	return connect.NewResponse(activityv1.GetActivityHeatmapResponse_builder{Days: heatmapDays}.Build()), nil
}

// explorerOrder maps the request onto the reader's order. An unset sort and
// direction are time, newest first, the only order the explorer had before it
// took one. A property's source is always auto, which validation enforces.
func explorerOrder(msg *activityv1.GetEventExplorerRequest) events.ExplorerOrder {
	return events.ExplorerOrder{
		Sort:      explorerSort(msg.GetSort()),
		Ascending: msg.GetSortDirection() == activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_ASCENDING,
		Property:  msg.GetSortProperty().GetProperty(),
	}
}

// explorerSort maps the request's sort onto the reader's. An unset sort is
// time.
func explorerSort(sort activityv1.EventExplorerSort) events.ExplorerSort {
	switch sort {
	case activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_KIND:
		return events.ExplorerSortKind
	case activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_PROPERTY:
		return events.ExplorerSortProperty
	case activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_TIME:
		return events.ExplorerSortTime
	default:
		return events.ExplorerSortTime
	}
}

// pageTokenSortMismatch is the error for a page token replayed under an order
// other than the one it was issued under.
func pageTokenSortMismatch() error {
	return apperr.Invalid(apperr.ReasonInvalidPageToken,
		"page token was issued for a different sort or direction; restart from an empty token to change it")
}

func profileSessionSort(sort activityv1.ProfileSessionSort) events.ProfileSessionSort {
	switch sort {
	case activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_DURATION:
		return events.ProfileSessionSortDuration
	case activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_EVENT_COUNT:
		return events.ProfileSessionSortEventCount
	case activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_STARTED_AT:
		return events.ProfileSessionSortStartedAt
	default:
		return events.ProfileSessionSortStartedAt
	}
}

func (s *server) GetProfileSessions(
	ctx context.Context,
	req *connect.Request[activityv1.GetProfileSessionsRequest],
) (*connect.Response[activityv1.GetProfileSessionsResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	params := events.ProfileSessionsParams{
		ProjectID:   principal.Project.ID,
		DistinctID:  req.Msg.GetDistinctId(),
		PageSize:    req.Msg.GetPageSize(),
		Sort:        profileSessionSort(req.Msg.GetSort()),
		TimeRange:   req.Msg.GetTimeRange(),
		IncludeBots: req.Msg.GetIncludeBots(),
	}

	if req.Msg.GetPageToken() != "" {
		cursor, err := events.DecodeProfileSessionCursor(req.Msg.GetPageToken())
		if err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
		params.PageToken = cursor
	}

	sessions, nextCursor, err := s.eventsReader.GetProfileSessions(ctx, params)
	if err != nil {
		if errors.Is(err, events.ErrPageTokenSortMismatch) {
			return nil, pageTokenSortMismatch()
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	resp := activityv1.GetProfileSessionsResponse_builder{
		Sessions: make([]*activityv1.ProfileSession, len(sessions)),
	}.Build()
	for i, sess := range sessions {
		session := activityv1.ProfileSession_builder{
			SessionId:  proto.String(sess.SessionID),
			StartedAt:  timestamppb.New(sess.StartedAt),
			EndedAt:    timestamppb.New(sess.EndedAt),
			EventCount: proto.Int64(sess.EventCount),
			Browser:    proto.String(sess.Browser),
			Os:         proto.String(sess.OS),
			Device:     proto.String(sess.Device),
			Platform:   proto.String(sess.Platform),
			Bot:        proto.Bool(sess.Bot),
			Recorded:   proto.Bool(sess.HasRecording),
		}.Build()
		if sess.Assistant != nil {
			session.SetAssistant(activityv1.SessionAssistant_builder{Name: proto.String(sess.Assistant.Name)}.Build())
		}
		resp.GetSessions()[i] = session
	}
	if nextCursor != nil {
		token, err := nextCursor.Encode()
		if err != nil {
			slog.ErrorContext(ctx, "failed to encode pagination cursor", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		resp.SetNextPageToken(token)
	}

	return connect.NewResponse(resp), nil
}

func (s *server) GetProfileStats(
	ctx context.Context,
	req *connect.Request[activityv1.GetProfileStatsRequest],
) (*connect.Response[activityv1.GetProfileStatsResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	stats, heatmap, err := s.eventsReader.GetProfileStats(ctx, events.ProfileStatsParams{
		ProjectID:   principal.Project.ID,
		DistinctID:  req.Msg.GetDistinctId(),
		IncludeBots: req.Msg.GetIncludeBots(),
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	resp := &activityv1.GetProfileStatsResponse{}

	if stats != nil {
		resp.SetStats(activityv1.ProfileStats_builder{
			FirstSeen:      timestamppb.New(stats.FirstSeen),
			TotalEvents:    proto.Int64(stats.TotalEvents),
			Browser:        proto.String(stats.Browser),
			BrowserVersion: proto.String(stats.BrowserVersion),
			Os:             proto.String(stats.OS),
			OsVersion:      proto.String(stats.OSVersion),
			Device:         proto.String(stats.Device),
			Country:        proto.String(stats.Country),
			City:           proto.String(stats.City),
		}.Build())
		if !stats.LastSeen.IsZero() {
			resp.GetStats().SetLastSeen(timestamppb.New(stats.LastSeen))
		}
	}

	resp.SetHeatmap(make([]*activityv1.HeatmapDay, len(heatmap)))
	for i, d := range heatmap {
		resp.GetHeatmap()[i] = activityv1.HeatmapDay_builder{Date: proto.String(d.Date), Count: proto.Int64(d.Count)}.Build()
	}

	profile, err := s.profilesRead.GetProfileByIDAndProjectID(ctx, dbread.GetProfileByIDAndProjectIDParams{
		ID:        req.Msg.GetDistinctId(),
		ProjectID: principal.Project.ID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.ErrorContext(ctx, "failed to get profile properties",
			slogx.Error(err),
			slog.String("project_id", principal.Project.ID),
			slog.String("distinct_id", req.Msg.GetDistinctId()))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	if err == nil {
		props, err := structpb.NewStruct(profile.Properties)
		if err != nil {
			slog.ErrorContext(ctx, "failed to convert profile properties to struct",
				slogx.Error(err),
				slog.String("project_id", principal.Project.ID),
				slog.String("distinct_id", req.Msg.GetDistinctId()))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		resp.SetProperties(props)
	}

	return connect.NewResponse(resp), nil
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

	schema, err := s.insightsService.GetFilterSchema(ctx, projectID, req.Msg.GetEventKind(), req.Msg.GetAllowedTypes())
	if err != nil {
		return nil, rpc.InsightErr(err)
	}

	return connect.NewResponse(schema), nil
}

func (s *server) GetPropertyValues(
	ctx context.Context,
	req *connect.Request[activityv1.GetPropertyValuesRequest],
) (*connect.Response[activityv1.GetPropertyValuesResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	values, err := s.insightsService.GetPropertyValues(ctx, projectID, req.Msg.GetPropertyKey(), req.Msg.GetEventKind(), req.Msg.GetSource())
	if err != nil {
		return nil, rpc.InsightErr(err)
	}

	return connect.NewResponse(activityv1.GetPropertyValuesResponse_builder{Values: values}.Build()), nil
}
