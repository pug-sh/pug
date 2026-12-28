package campaigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	StatusScheduled  = "scheduled"
	StatusInProgress = "in-progress"
	StatusComplete   = "complete"
	StatusFail       = "fail"
)

// ClaimLength is how long a delivery has its campaign to itself. The delivery has to
// end before that.
const ClaimLength = 30 * time.Second

// ErrBeingSent is the answer to an edit of a campaign that a delivery has.
var ErrBeingSent = errors.New("campaign is being sent")

type Service struct {
	read        *dbread.Queries
	write       *dbwrite.Queries
	projectsSvc *projects.Service
	producer    jetstream.JetStream
}

func NewService(pgRO *pgxpool.Pool, pgW *pgxpool.Pool, projectsSvc *projects.Service, producer jetstream.JetStream) *Service {
	return &Service{
		read:        dbread.New(pgRO),
		write:       dbwrite.New(pgW),
		projectsSvc: projectsSvc,
		producer:    producer,
	}
}

func (s *Service) CreateCampaign(ctx context.Context, arg dbwrite.CreateCampaignParams) (dbwrite.Campaign, error) {
	campaign, err := s.write.CreateCampaign(ctx, arg)
	if err != nil {
		slog.ErrorContext(ctx, "failed to create campaign", slogx.Error(err),
			slog.String("project_id", arg.ProjectID), slog.String("campaign_name", arg.Name))
		telemetry.RecordError(ctx, err)
		return campaign, err
	}

	if err := s.sendCampaignToNATS(ctx, campaign); err != nil {
		slog.ErrorContext(ctx, "failed to send campaign to NATS", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
	}

	return campaign, nil
}

func (s *Service) GetCampaignByID(ctx context.Context, id string) (dbread.Campaign, error) {
	return s.read.GetCampaignByID(ctx, id)
}

func (s *Service) GetCampaignByIDAndProjectID(ctx context.Context, id string, projectID string) (dbread.Campaign, error) {
	return s.read.GetCampaignByIDAndProjectID(ctx, dbread.GetCampaignByIDAndProjectIDParams{
		ID:        id,
		ProjectID: projectID,
	})
}

func (s *Service) GetCampaignsByProjectID(ctx context.Context, projectID string) ([]dbread.Campaign, error) {
	return s.read.GetCampaignsByProjectID(ctx, projectID)
}

func (s *Service) GetScheduledCampaigns(ctx context.Context) ([]dbread.Campaign, error) {
	return s.read.GetScheduledCampaigns(ctx)
}

func (s *Service) DeleteCampaign(ctx context.Context, id string, projectID string) error {
	return s.write.DeleteCampaign(ctx, dbwrite.DeleteCampaignParams{
		ID:        id,
		ProjectID: projectID,
	})
}

func (s *Service) UpdateCampaign(ctx context.Context, arg dbwrite.UpdateCampaignParams) (dbwrite.Campaign, error) {
	arg.ClaimSeconds = ClaimLength.Seconds()
	campaign, err := s.write.UpdateCampaign(ctx, arg)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = s.GetCampaignByIDAndProjectID(ctx, arg.ID, arg.ProjectID)
		if err == nil {
			return campaign, ErrBeingSent
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return campaign, err
		}
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to update campaign", slogx.Error(err),
			slog.String("campaign_id", arg.ID), slog.String("project_id", arg.ProjectID))
		telemetry.RecordError(ctx, err)
		return campaign, err
	}

	// The worker sends whatever is published, so a campaign it already took would go out twice.
	if campaign.Status != StatusScheduled {
		return campaign, nil
	}

	if err := s.sendCampaignToNATS(ctx, campaign); err != nil {
		slog.ErrorContext(ctx, "failed to send updated campaign to NATS", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
	}

	return campaign, nil
}

// CampaignMessage is the payload published to NATS for campaign processing. It counts
// for one time only: a campaign that gets another also gets another message, with
// retries of its own.
type CampaignMessage struct {
	CampaignID    string    `json:"campaign_id"`
	ProjectID     string    `json:"project_id"`
	ScheduledTime time.Time `json:"scheduled_time"`
}

// NewCampaignMessage takes the campaign as it was read, since the database rounds times.
func NewCampaignMessage(campaign dbread.Campaign) CampaignMessage {
	return CampaignMessage{
		CampaignID:    campaign.ID,
		ProjectID:     campaign.ProjectID,
		ScheduledTime: campaign.ScheduledTime.Time,
	}
}

func (s *Service) sendCampaignToNATS(ctx context.Context, campaign dbwrite.Campaign) error {
	if campaign.ScheduledTime.Time.After(time.Now()) {
		slog.InfoContext(ctx, "campaign scheduled for the future, skipping immediate publish",
			slog.String("campaign_id", campaign.ID),
			slog.Time("scheduled_time", campaign.ScheduledTime.Time))
		return nil
	}

	data, err := json.Marshal(NewCampaignMessage(dbread.Campaign(campaign)))
	if err != nil {
		return fmt.Errorf("failed to marshal campaign message: %w", err)
	}

	if _, err = s.producer.Publish(ctx, nats.CampaignScheduledSubject, data); err != nil {
		return fmt.Errorf("failed to send campaign to NATS: %w", err)
	}

	return nil
}

func (s *Service) UpdateCampaignStatus(ctx context.Context, id, status string) error {
	_, err := s.write.UpdateCampaignStatus(ctx, dbwrite.UpdateCampaignStatusParams{
		ID:     id,
		Status: status,
	})
	return err
}

func (s *Service) ProjectExistsForOrgMember(ctx context.Context, projectID string, customerID string) (bool, error) {
	return s.projectsSvc.ProjectExistsForOrgMember(ctx, projectID, customerID)
}
