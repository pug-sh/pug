package campaigns

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"

	campaignsvc "github.com/pug-sh/pug/internal/core/campaigns"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type campaignPublisher struct {
	jetstream.JetStream
	messages [][]byte
}

func (p *campaignPublisher) Publish(_ context.Context, _ string, data []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	p.messages = append(p.messages, data)
	return &jetstream.PubAck{}, nil
}

type sendNotification func(context.Context, dbread.Campaign, dbread.ProfileDevice) error

func (send sendNotification) SendNotification(ctx context.Context, campaign dbread.Campaign, device dbread.ProfileDevice) error {
	return send(ctx, campaign, device)
}

func TestProcessCampaign(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	write := dbwrite.New(pg.PgW)
	orgID := xid.New().String()
	if _, err := write.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Campaign Org"}); err != nil {
		t.Fatal(err)
	}
	projectsService := projects.NewService(pg.PgRO, pg.PgW, nil)
	project, err := projectsService.CreateProject(ctx, orgID, "Campaign Project", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := write.SaveProfileDevice(ctx, dbwrite.SaveProfileDeviceParams{
		ID: xid.New().String(), Platform: "android", ProjectID: project.ID, Status: "active", Token: "test",
	}); err != nil {
		t.Fatal(err)
	}

	publisher := &campaignPublisher{}
	service := campaignsvc.NewService(pg.PgRO, pg.PgW, projectsService, publisher)
	newDueCampaign := func(t *testing.T) (string, []byte) {
		t.Helper()
		id := xid.New().String()
		if _, err := service.CreateCampaign(t.Context(), dbwrite.CreateCampaignParams{
			ID: id, Name: "Campaign", ProjectID: project.ID, Status: campaignsvc.StatusScheduled,
			NotificationData: map[string]any{"title": "Campaign"},
			ScheduledTime:    postgres.NewTimestamptz(time.Now().Add(time.Hour)),
		}); err != nil {
			t.Fatal(err)
		}
		before := len(publisher.messages)
		// Queue the campaign through the update path introduced in #414.
		if _, err := service.UpdateCampaign(t.Context(), dbwrite.UpdateCampaignParams{
			ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(-time.Minute)),
		}); err != nil {
			t.Fatal(err)
		}
		if len(publisher.messages) != before+1 {
			t.Fatal("making the campaign due should queue a delivery")
		}
		return id, publisher.messages[before]
	}
	assertStatus := func(t *testing.T, id, want string) {
		t.Helper()
		campaign, err := service.GetCampaignByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if campaign.Status != want {
			t.Errorf("campaign status = %q, want %q", campaign.Status, want)
		}
	}

	// After a failed attempt, only the message's own retries may send the campaign.
	assertLeftToRetries := func(t *testing.T, id string) {
		t.Helper()
		assertStatus(t, id, campaignsvc.StatusInProgress)
		due, err := service.GetScheduledCampaigns(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(due, func(c dbread.Campaign) bool { return c.ID == id }) {
			t.Error("the scheduler would queue the campaign again on every poll")
		}
	}

	t.Run("postponed", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		if _, err := service.UpdateCampaign(t.Context(), dbwrite.UpdateCampaignParams{
			ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(time.Hour)),
		}); err != nil {
			t.Fatal(err)
		}
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			t.Error("a postponed campaign was sent by its stale message")
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusScheduled)
	})

	t.Run("redelivered", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		sends := 0
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			sends++
			return nil
		})
		for range 2 {
			if err := worker.ProcessMessage(t.Context(), queued); err != nil {
				t.Fatal(err)
			}
		}
		if sends != 1 {
			t.Errorf("delivery attempts = %d, want 1", sends)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("concurrent duplicate", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		first := NewWorker(pg.PgRO, pg.PgW)
		duplicate := NewWorker(pg.PgRO, pg.PgW)
		duplicate.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			t.Error("a second worker sent a campaign while the first was still delivering")
			return nil
		})
		first.deliveryService = sendNotification(func(ctx context.Context, _ dbread.Campaign, _ dbread.ProfileDevice) error {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			return duplicate.ProcessMessage(ctx, queued)
		})
		if err := first.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("retry started by the previous worker", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		if err := service.UpdateCampaignStatus(t.Context(), id, campaignsvc.StatusInProgress); err != nil {
			t.Fatal(err)
		}
		worker := NewWorker(pg.PgRO, pg.PgW)
		sends := 0
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			sends++
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		if sends != 1 {
			t.Errorf("delivery attempts = %d, want 1", sends)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("failed delivery can retry", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			return errors.New("provider unavailable")
		})
		if err := worker.ProcessMessage(t.Context(), queued); err == nil {
			t.Fatal("all deliveries failed, expected a retry")
		}
		assertLeftToRetries(t, id)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error { return nil })
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("postponed after a failed delivery", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			return errors.New("provider unavailable")
		})
		if err := worker.ProcessMessage(t.Context(), queued); err == nil {
			t.Fatal("all deliveries failed, expected a retry")
		}
		if _, err := service.UpdateCampaign(t.Context(), dbwrite.UpdateCampaignParams{
			ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(time.Hour)),
		}); err != nil {
			t.Fatal(err)
		}
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			t.Error("a postponed campaign was sent by a retry")
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusScheduled)
	})

	t.Run("read-only connection leaves the campaign scheduled", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		cfg := pg.PgW.Config()
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		readOnly, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer readOnly.Close()

		worker := NewWorker(pg.PgRO, readOnly)
		if err := worker.ProcessMessage(t.Context(), queued); err == nil {
			t.Fatal("a campaign that can't be started should return an error for retry")
		}
		assertStatus(t, id, campaignsvc.StatusScheduled)
	})

	t.Run("device lookup failure can retry", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		reader, err := pgxpool.NewWithConfig(t.Context(), pg.PgRO.Config())
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()

		worker := NewWorker(reader, pg.PgW)
		if err := worker.ProcessMessage(t.Context(), queued); err == nil {
			t.Fatal("failed device lookup should return an error for retry")
		}
		assertLeftToRetries(t, id)
	})

	t.Run("delivery cut off by the processing timeout can retry", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			cancel()
			return nil
		})
		if err := worker.ProcessMessage(ctx, queued); err == nil {
			t.Fatal("failed status write should return an error for retry")
		}
		assertLeftToRetries(t, id)
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})
}
