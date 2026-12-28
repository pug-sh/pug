package campaigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/core/campaigns"
	"github.com/pug-sh/pug/internal/core/delivery"
	devicessvc "github.com/pug-sh/pug/internal/core/devices"
	"github.com/pug-sh/pug/internal/core/projects"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

type Worker struct {
	pgW             *pgxpool.Pool
	deviceService   *devicessvc.Service
	deliveryService delivery.Service
}

func NewWorker(pgRO *pgxpool.Pool, pgW *pgxpool.Pool) *Worker {
	projectsSvc := projects.NewService(pgRO, pgW, nil)
	return &Worker{
		pgW:             pgW,
		deviceService:   devicessvc.NewService(pgRO, pgW),
		deliveryService: delivery.NewRouter(pgRO, pgW, projectsSvc),
	}
}

func (w *Worker) ProcessMessage(ctx context.Context, data []byte) error {
	var msg campaigns.CampaignMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		slog.ErrorContext(ctx, "failed to unmarshal campaign message", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(fmt.Errorf("failed to unmarshal campaign message: %w", err)).
			With("worker", "campaigns")
	}

	if msg.CampaignID == "" {
		err := errors.New("campaign message missing campaign_id")
		slog.ErrorContext(ctx, "campaign message missing campaign_id", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(err).With("worker", "campaigns")
	}

	if err := dbwrite.New(w.pgW).StartDueCampaign(ctx, dbwrite.StartDueCampaignParams{
		ID: msg.CampaignID, ProjectID: msg.ProjectID,
	}); err != nil {
		slog.ErrorContext(ctx, "failed to set campaign in-progress", slogx.Error(err), slog.String("campaign_id", msg.CampaignID))
		telemetry.RecordError(ctx, err)
		return fmt.Errorf("failed to start campaign %s: %w", msg.CampaignID, err)
	}

	// Hold the row lock until the final status is saved. Another delivery skips
	// the locked row, while an edit waits and takes effect after this delivery.
	// Rolling back a failed attempt leaves the campaign in progress: messages
	// already queued may retry it, and the scheduler doesn't queue it again.
	err := pgx.BeginFunc(ctx, w.pgW, func(tx pgx.Tx) error {
		write := dbwrite.New(tx)
		campaign, err := write.ClaimDueCampaign(ctx, dbwrite.ClaimDueCampaignParams{
			ID: msg.CampaignID, ProjectID: msg.ProjectID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim due campaign: %w", err)
		}

		slog.InfoContext(ctx, "Processing campaign", slog.String("campaign_id", campaign.ID))
		status, err := w.deliver(ctx, dbread.Campaign(campaign))
		if err != nil {
			return err
		}
		if _, err := write.UpdateCampaignStatus(ctx, dbwrite.UpdateCampaignStatusParams{ID: campaign.ID, Status: status}); err != nil {
			return fmt.Errorf("update campaign status to %s: %w", status, err)
		}
		return nil
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to process campaign", slogx.Error(err), slog.String("campaign_id", msg.CampaignID))
		telemetry.RecordError(ctx, err)
	}
	return err
}

func (w *Worker) deliver(ctx context.Context, campaign dbread.Campaign) (string, error) {
	const pageSize = 100
	var (
		afterID    string
		failCount  int
		totalCount int
	)
	for {
		devices, err := w.deviceService.GetActiveDevicesByProject(ctx, campaign.ProjectID, afterID, pageSize)
		if err != nil {
			return "", fmt.Errorf("failed to get active devices for project %s: %w", campaign.ProjectID, err)
		}

		for _, device := range devices {
			if err := w.deliveryService.SendNotification(ctx, campaign, device); err != nil {
				failCount++
				// SendNotification logs+records at source per the log-at-source convention;
				// this Warn captures only the wrapper disposition (one device counted as failed).
				slog.WarnContext(ctx, "device notification counted as failed",
					slog.String("device_id", device.ID),
					slog.String("campaign_id", campaign.ID),
					slogx.Error(err))
			}
		}

		totalCount += len(devices)
		if len(devices) < pageSize {
			break
		}
		afterID = devices[len(devices)-1].ID
	}

	// All deliveries failed, so the broker can retry this campaign.
	if failCount > 0 && failCount == totalCount {
		return "", fmt.Errorf("campaign %s: all %d deliveries failed", campaign.ID, totalCount)
	}

	finalStatus := campaigns.StatusComplete
	if failCount > 0 {
		finalStatus = campaigns.StatusFail
		slog.WarnContext(ctx, "campaign delivered with partial failures",
			slog.String("campaign_id", campaign.ID),
			slog.Int("fail_count", failCount),
			slog.Int("total_count", totalCount))
	}

	return finalStatus, nil
}
