package campaigns

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/campaigns"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	campaignsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/campaigns/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/rs/xid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// campaignService is the campaigns.Service surface the handler depends on,
// defined consumer-side so handlers can be unit-tested with a fake.
type campaignService interface {
	CreateCampaign(ctx context.Context, arg dbwrite.CreateCampaignParams) (dbwrite.Campaign, error)
	GetCampaignByIDAndProjectID(ctx context.Context, id, projectID string) (dbread.Campaign, error)
	GetCampaignsByProjectID(ctx context.Context, projectID string) ([]dbread.Campaign, error)
	DeleteCampaign(ctx context.Context, id, projectID string) error
	UpdateCampaign(ctx context.Context, arg dbwrite.UpdateCampaignParams) (dbwrite.Campaign, error)
}

type server struct {
	service  campaignService
	producer jetstream.JetStream
}

func (s *server) Get(
	ctx context.Context,
	req *connect.Request[campaignsv1.GetRequest],
) (*connect.Response[campaignsv1.GetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	campaignID := req.Msg.GetId()
	campaign, err := s.service.GetCampaignByIDAndProjectID(ctx, campaignID, principal.Project.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apperr.NotFound(apperr.ReasonCampaignNotFound, "campaign not found",
				apperr.Resource("campaign", campaignID))
		}
		slog.ErrorContext(ctx, "failed getting campaign", slogx.Error(err), slog.String("campaign_id", campaignID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	campaignProto, err := roToRPCMsg(campaign)
	if err != nil {
		slog.ErrorContext(ctx, "failed to convert campaign to proto", slogx.Error(err), slog.String("campaign_id", campaignID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(campaignsv1.GetResponse_builder{
		Campaign: campaignProto,
	}.Build()), nil
}

func (s *server) BatchGet(
	ctx context.Context,
	req *connect.Request[campaignsv1.BatchGetRequest],
) (*connect.Response[campaignsv1.BatchGetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	campaigns, err := s.service.GetCampaignsByProjectID(ctx, projectID)
	if err != nil {
		slog.ErrorContext(ctx, "failed getting campaigns by project ID", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	campaignProtos := make([]*campaignsv1.Campaign, len(campaigns))
	for i, c := range campaigns {
		proto, err := roToRPCMsg(c)
		if err != nil {
			slog.ErrorContext(ctx, "failed to convert campaign to proto", slogx.Error(err), slog.String("campaign_id", c.ID))
			telemetry.RecordError(ctx, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		campaignProtos[i] = proto
	}

	return connect.NewResponse(campaignsv1.BatchGetResponse_builder{
		Campaigns: campaignProtos,
	}.Build()), nil
}

func (s *server) Create(
	ctx context.Context,
	req *connect.Request[campaignsv1.CreateRequest],
) (*connect.Response[campaignsv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	var scheduledTimeParam *timestamppb.Timestamp
	if !req.Msg.HasScheduledTime() {
		scheduledTimeParam = timestamppb.Now()
	} else {
		scheduledTimeParam = req.Msg.GetScheduledTime()
	}

	var notificationData map[string]any
	if err := json.Unmarshal(req.Msg.GetNotificationData(), &notificationData); err != nil {
		return nil, apperr.Invalid(apperr.ReasonInvalidNotificationData, "notification_data is not valid JSON")
	}

	campaign, err := s.service.CreateCampaign(ctx, dbwrite.CreateCampaignParams{
		ID:               xid.New().String(),
		Name:             req.Msg.GetName(),
		ProjectID:        projectID,
		NotificationData: notificationData,
		ScheduledTime:    postgres.NewTimestamptz(scheduledTimeParam.AsTime()),
		Status:           campaigns.StatusScheduled,
	})
	if err != nil {
		// Service logs+records at source per the log-at-source convention.
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	campaignProto, err := wToRPCMsg(campaign)
	if err != nil {
		slog.ErrorContext(ctx, "failed to convert campaign to proto", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(campaignsv1.CreateResponse_builder{
		Campaign: campaignProto,
	}.Build()), nil
}

func (s *server) Delete(
	ctx context.Context,
	req *connect.Request[campaignsv1.DeleteRequest],
) (*connect.Response[campaignsv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	projectID := principal.Project.ID

	campaignID := req.Msg.GetId()
	err = s.service.DeleteCampaign(ctx, campaignID, projectID)
	if err != nil {
		slog.ErrorContext(ctx, "failed deleting campaign", slogx.Error(err), slog.String("campaign_id", campaignID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	resp := connect.NewResponse(&campaignsv1.DeleteResponse{})

	return resp, nil
}

func (s *server) Update(
	ctx context.Context,
	req *connect.Request[campaignsv1.UpdateRequest],
) (*connect.Response[campaignsv1.UpdateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	if data := req.Msg.GetNotificationData(); len(data) > 0 {
		var object map[string]any
		if err := json.Unmarshal(data, &object); err != nil || object == nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidNotificationData, "notification_data is not a JSON object")
		}
	}

	// SQL uses COALESCE to preserve existing values for empty/null fields
	campaign, err := s.service.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
		ID:               req.Msg.GetId(),
		ProjectID:        principal.Project.ID,
		Name:             req.Msg.GetName(),
		NotificationData: string(req.Msg.GetNotificationData()),
		ScheduledTime:    postgres.TimestampToTimestamptz(req.Msg.GetScheduledTime()),
	})
	if errors.Is(err, campaigns.ErrBeingSent) {
		return nil, apperr.FailedPrecondition(apperr.ReasonCampaignBeingSent,
			"the campaign is being sent, so it can't be edited right now")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.NotFound(apperr.ReasonCampaignNotFound, "campaign not found",
			apperr.Resource("campaign", req.Msg.GetId()))
	}
	if err != nil {
		// Service logs+records at source per the log-at-source convention.
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	campaignProto, err := wToRPCMsg(campaign)
	if err != nil {
		slog.ErrorContext(ctx, "failed to convert campaign to proto", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(campaignsv1.UpdateResponse_builder{
		Campaign: campaignProto,
	}.Build()), nil
}

func NewServer(pgRO *pgxpool.Pool, pgW *pgxpool.Pool, producer jetstream.JetStream) *server {
	projectsSvc := projects.NewService(pgRO, pgW, nil)
	service := campaigns.NewService(pgRO, pgW, projectsSvc, producer)

	return &server{
		service:  service,
		producer: producer,
	}
}
