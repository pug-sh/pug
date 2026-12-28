package campaigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	campaignsvc "github.com/pug-sh/pug/internal/core/campaigns"
	"github.com/pug-sh/pug/internal/core/projects"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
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

// queuedMessage counts how often its broker's wait started again.
type queuedMessage struct {
	jetstream.Msg
	data       []byte
	inProgress error
	restarts   int
}

func (m *queuedMessage) Data() []byte { return m.data }

func (m *queuedMessage) InProgress() error {
	m.restarts++
	return m.inProgress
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
			if err := duplicate.ProcessMessage(ctx, queued); err == nil {
				t.Error("the duplicate was dropped while the first delivery could still fail")
			}
			return nil
		})
		if err := first.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
		if err := duplicate.ProcessMessage(t.Context(), queued); err != nil {
			t.Errorf("the duplicate of a finished campaign came back: %v", err)
		}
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

	t.Run("another time after a failed delivery has its own retries", func(t *testing.T) {
		id, old := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		sends := 0
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			sends++
			if sends == 1 {
				return errors.New("provider unavailable")
			}
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), old); err == nil {
			t.Fatal("all deliveries failed, expected a retry")
		}
		before := len(publisher.messages)
		if _, err := service.UpdateCampaign(t.Context(), dbwrite.UpdateCampaignParams{
			ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(-time.Second)),
		}); err != nil {
			t.Fatal(err)
		}
		if len(publisher.messages) != before+1 {
			t.Fatal("a campaign that is due at another time should be queued for it")
		}

		// This may be the old message's last try. If it failed, nothing would send the campaign.
		if err := worker.ProcessMessage(t.Context(), old); err != nil {
			t.Fatal(err)
		}
		if sends != 1 {
			t.Error("the message for the earlier time sent the campaign")
		}
		assertStatus(t, id, campaignsvc.StatusScheduled)

		due, err := service.GetScheduledCampaigns(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(due, func(c dbread.Campaign) bool { return c.ID == id })
		if i < 0 {
			t.Fatal("the scheduler wouldn't queue the campaign for its new time")
		}
		polled, err := json.Marshal(campaignsvc.NewCampaignMessage(due[i]))
		if err != nil {
			t.Fatal(err)
		}
		for _, queued := range [][]byte{polled, publisher.messages[before]} {
			if err := worker.ProcessMessage(t.Context(), queued); err != nil {
				t.Fatal(err)
			}
		}
		if sends != 2 {
			t.Errorf("delivery attempts = %d, want one more for the new time", sends)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("queued before messages had a time", func(t *testing.T) {
		id, _ := newDueCampaign(t)
		queued := fmt.Appendf(nil, `{"campaign_id":%q,"project_id":%q}`, id, project.ID)
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(ctx context.Context, _ dbread.Campaign, _ dbread.ProfileDevice) error {
			if err := worker.ProcessMessage(ctx, queued); err == nil {
				t.Error("a second copy was dropped while the delivery could still fail")
			}
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	for _, sendErr := range []error{nil, errors.New("provider unavailable")} {
		t.Run(fmt.Sprintf("postponed once its claim was over, send error %v", sendErr), func(t *testing.T) {
			id, queued := newDueCampaign(t)
			worker := NewWorker(pg.PgRO, pg.PgW)
			worker.deliveryService = sendNotification(func(ctx context.Context, _ dbread.Campaign, _ dbread.ProfileDevice) error {
				// ClaimSeconds is 0, as if this delivery had taken longer than its claim.
				if _, err := write.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
					ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(time.Hour)),
				}); err != nil {
					t.Error(err)
				}
				return sendErr
			})
			if err := worker.ProcessMessage(t.Context(), queued); (err == nil) != (sendErr == nil) {
				t.Errorf("error = %v after the send error %v", err, sendErr)
			}
			assertStatus(t, id, campaignsvc.StatusScheduled)
		})
	}

	t.Run("edited while a retry claims it", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			return errors.New("provider unavailable")
		})
		if err := worker.ProcessMessage(t.Context(), queued); err == nil {
			t.Fatal("all deliveries failed, expected a retry")
		}
		sent := ""
		worker.deliveryService = sendNotification(func(_ context.Context, campaign dbread.Campaign, _ dbread.ProfileDevice) error {
			sent += campaign.Name
			return nil
		})

		edit, err := pg.PgW.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = edit.Rollback(context.WithoutCancel(t.Context())) }()
		if _, err := dbwrite.New(edit).UpdateCampaign(t.Context(), dbwrite.UpdateCampaignParams{
			ID: id, ProjectID: project.ID, Name: "Renamed",
		}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- worker.ProcessMessage(t.Context(), queued) }()
		for waiting := false; !waiting; {
			select {
			case err := <-done:
				t.Fatalf("the retry didn't wait for the edit (error: %v), and nothing else sends the campaign", err)
			case <-time.After(10 * time.Millisecond):
			}
			if err := pg.PgRO.QueryRow(t.Context(), `select exists (select 1 from pg_stat_activity
				where datname = current_database() and wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if err := edit.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if sent != "Renamed" {
			t.Errorf("sent %q, want one delivery of the edited campaign", sent)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("edited during a delivery", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		worker := NewWorker(pg.PgRO, pg.PgW)
		worker.deliveryService = sendNotification(func(ctx context.Context, _ dbread.Campaign, _ dbread.ProfileDevice) error {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if _, err := service.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
				ID: id, ProjectID: project.ID, ScheduledTime: postgres.NewTimestamptz(time.Now().Add(time.Hour)),
			}); !errors.Is(err, campaignsvc.ErrBeingSent) {
				t.Errorf("error = %v, want the edit refused at once: this delivery can't be postponed any more", err)
			}
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	t.Run("delivery holds no writer connection", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		cfg := pg.PgW.Config()
		cfg.MaxConns = 1
		writer, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		worker := NewWorker(pg.PgRO, writer)
		worker.deliveryService = sendNotification(func(ctx context.Context, _ dbread.Campaign, _ dbread.ProfileDevice) error {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := writer.Ping(ctx); err != nil {
				t.Errorf("a slow delivery would keep other campaigns from the database: %v", err)
			}
			return nil
		})
		if err := worker.ProcessMessage(t.Context(), queued); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, id, campaignsvc.StatusComplete)
	})

	claimedFor := func(t *testing.T, id string, age time.Duration) {
		t.Helper()
		if _, err := pg.PgW.Exec(t.Context(), `update campaigns
			set status = 'in-progress', start_time = now() - $2::interval where id = $1`, id, age); err != nil {
			t.Fatal(err)
		}
	}
	config := workerConfig(&natsworker.ConsumerConfig{})
	for _, tc := range []struct {
		name  string
		age   time.Duration // of a claim that nobody gave up
		sends int
	}{
		{"another delivery may still run", config.ProcessingTimeout, 0},
		{"retry after a failure that kept its claim", config.BackOff[0], 1},
		{"retry after a worker died", config.AckWait - config.ProcessingTimeout, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, queued := newDueCampaign(t)
			claimedFor(t, id, tc.age)
			worker := NewWorker(pg.PgRO, pg.PgW)
			sends := 0
			worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
				sends++
				return nil
			})
			if err := worker.ProcessMessage(t.Context(), queued); (err == nil) != (tc.sends == 1) {
				t.Errorf("error = %v, want one only while the campaign is taken", err)
			}
			if sends != tc.sends {
				t.Errorf("delivery attempts = %d, want %d", sends, tc.sends)
			}
		})
	}

	t.Run("no answer to whether it is still due", func(t *testing.T) {
		id, queued := newDueCampaign(t)
		claimedFor(t, id, time.Second)
		cfg := pg.PgW.Config()
		queries, lost := 0, errors.New("connection lost")
		cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			if queries++; queries > 1 { // The first is the claim.
				return true, lost
			}
			return true, nil
		}
		writer, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if err := NewWorker(pg.PgRO, writer).ProcessMessage(t.Context(), queued); !errors.Is(err, lost) {
			t.Errorf("error = %v, want %v: the other delivery can still fail, so the message has to come back", err, lost)
		}
	})

	for _, sendErr := range []error{nil, errors.New("provider unavailable")} {
		t.Run(fmt.Sprintf("lost its claim to another delivery, send error %v", sendErr), func(t *testing.T) {
			id, queued := newDueCampaign(t)
			worker := NewWorker(pg.PgRO, pg.PgW)
			worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
				claimedFor(t, id, time.Second)
				return sendErr
			})
			if err := worker.ProcessMessage(t.Context(), queued); (err == nil) != (sendErr == nil) {
				t.Errorf("error = %v after the send error %v", err, sendErr)
			}
			campaign, err := service.GetCampaignByID(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if campaign.Status != campaignsvc.StatusInProgress || !campaign.StartTime.Valid {
				t.Errorf("status %s, claimed %t: the other delivery should still have the campaign",
					campaign.Status, campaign.StartTime.Valid)
			}
		})
	}

	for _, noAnswer := range []error{nil, errors.New("no connection to the broker")} {
		t.Run(fmt.Sprintf("stood in the worker's queue, error from the broker %v", noAnswer), func(t *testing.T) {
			id, queued := newDueCampaign(t)
			worker := NewWorker(pg.PgRO, pg.PgW)
			msg := &queuedMessage{data: queued, inProgress: noAnswer}
			worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
				if msg.restarts != 1 {
					t.Error("sent before the broker was asked to start its wait again")
				}
				return nil
			})
			if err := handler(worker)(t.Context(), msg); err != nil {
				t.Fatal(err)
			}
			assertStatus(t, id, campaignsvc.StatusComplete)
		})
	}

	t.Run("can't give up its claim", func(t *testing.T) {
		_, queued := newDueCampaign(t)
		cfg := pg.PgW.Config()
		queries, lost := 0, errors.New("connection lost")
		cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			if queries++; queries > 1 { // The first is the claim.
				return true, lost
			}
			return true, nil
		}
		writer, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		worker := NewWorker(pg.PgRO, writer)
		worker.deliveryService = sendNotification(func(context.Context, dbread.Campaign, dbread.ProfileDevice) error {
			return errors.New("provider unavailable")
		})
		spans := tracetest.NewInMemoryExporter()
		ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)).Tracer("test").Start(t.Context(), "message")
		if err := worker.ProcessMessage(ctx, queued); !errors.Is(err, lost) {
			t.Errorf("error = %v, want it to hold %v", err, lost)
		}
		span.End()
		if recorded := fmt.Sprint(spans.GetSpans()[0].Events); !strings.Contains(recorded, lost.Error()) {
			t.Errorf("recorded %s, want %v too", recorded, lost)
		}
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
			t.Fatal("a failed claim should return an error for retry")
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
