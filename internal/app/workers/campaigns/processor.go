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

	// No transaction stays open while the pushes go out: slow ones would use up the
	// writer's connections, and an edit would wait for them.
	campaign, err := dbwrite.New(w.pgW).ClaimDueCampaign(ctx, dbwrite.ClaimDueCampaignParams{
		ID: msg.CampaignID, ProjectID: msg.ProjectID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return w.retryWhileDue(ctx, msg)
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to claim campaign", slogx.Error(err), slog.String("campaign_id", msg.CampaignID))
		telemetry.RecordError(ctx, err)
		return fmt.Errorf("failed to claim campaign %s: %w", msg.CampaignID, err)
	}

	slog.InfoContext(ctx, "Processing campaign", slog.String("campaign_id", campaign.ID))
	if err := w.deliverAndSave(ctx, campaign); err != nil {
		slog.ErrorContext(ctx, "failed to process campaign", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
		w.release(ctx, campaign)
		return err
	}
	return nil
}

// retryWhileDue settles a message that couldn't claim its campaign. One that is
// finished, postponed or deleted needs nothing more. One that is still due is with
// another delivery, maybe this message's own from before its worker died, so the
// message has to come back.
func (w *Worker) retryWhileDue(ctx context.Context, msg campaigns.CampaignMessage) error {
	// Asked of the writer: a reader that lags behind could lose the message.
	due, err := dbread.New(w.pgW).IsCampaignDue(ctx, dbread.IsCampaignDueParams{
		ID: msg.CampaignID, ProjectID: msg.ProjectID,
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to check whether campaign is due", slogx.Error(err), slog.String("campaign_id", msg.CampaignID))
		telemetry.RecordError(ctx, err)
		return fmt.Errorf("failed to check whether campaign %s is due: %w", msg.CampaignID, err)
	}
	if !due {
		slog.InfoContext(ctx, "campaign is no longer due, dropping its message", slog.String("campaign_id", msg.CampaignID))
		return nil
	}
	slog.InfoContext(ctx, "campaign is already being delivered, retrying later", slog.String("campaign_id", msg.CampaignID))
	return fmt.Errorf("campaign %s is already being delivered", msg.CampaignID)
}

func (w *Worker) deliverAndSave(ctx context.Context, campaign dbwrite.Campaign) error {
	status, err := w.deliver(ctx, dbread.Campaign(campaign))
	if err != nil {
		return err
	}
	if _, err := dbwrite.New(w.pgW).UpdateCampaignStatus(ctx, dbwrite.UpdateCampaignStatusParams{
		ID: campaign.ID, Status: status,
	}); err != nil {
		return fmt.Errorf("update campaign status to %s: %w", status, err)
	}
	return nil
}

// release lets the next retry claim the campaign. If it fails, the claim lapses on
// its own.
func (w *Worker) release(ctx context.Context, campaign dbwrite.Campaign) {
	// The delivery may have failed because its time ran out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := dbwrite.New(w.pgW).ReleaseCampaign(ctx, dbwrite.ReleaseCampaignParams{
		ID: campaign.ID, StartTime: campaign.StartTime,
	}); err != nil {
		slog.ErrorContext(ctx, "failed to release campaign", slogx.Error(err), slog.String("campaign_id", campaign.ID))
		telemetry.RecordError(ctx, err)
	}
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
