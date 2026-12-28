package campaigns_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/campaigns"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestCampaignsService(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	db := testutil.SetupPostgres(t)
	ctx := context.Background()

	// Create an org and project, as campaigns have a foreign key to projects.
	write := dbwrite.New(db.PgW)
	if _, err := write.CreateOrg(ctx, dbwrite.CreateOrgParams{
		ID:          "org-camp-test",
		DisplayName: "Campaign Org",
	}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}

	projectsSvc := projects.NewService(db.PgRO, db.PgW, nil)
	project, err := projectsSvc.CreateProject(ctx, "org-camp-test", "Campaign Project", "")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Use nil for NATS producer: all campaigns use a future scheduled time,
	// so sendCampaignToNATS returns early without touching the producer.
	svc := campaigns.NewService(db.PgRO, db.PgW, projectsSvc, nil)

	futureTime := time.Now().Add(24 * time.Hour)

	// Campaign IDs use char(20) in PostgreSQL. Use xid to generate proper
	// 20-character IDs so values round-trip without padding issues.
	campID1 := xid.New().String()
	campID2 := xid.New().String()
	var campaignID string

	t.Run("CreateCampaign", func(t *testing.T) {
		camp, err := svc.CreateCampaign(ctx, dbwrite.CreateCampaignParams{
			ID:               campID1,
			Name:             "Test Campaign",
			ProjectID:        project.ID,
			NotificationData: map[string]any{"title": "Hello", "body": "World"},
			ScheduledTime:    postgres.NewTimestamptz(futureTime),
			Status:           campaigns.StatusScheduled,
		})
		if err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		campaignID = camp.ID

		if camp.ID != campID1 {
			t.Errorf("ID = %q, want %q", camp.ID, campID1)
		}
		if camp.Name != "Test Campaign" {
			t.Errorf("Name = %q, want %q", camp.Name, "Test Campaign")
		}
		if camp.ProjectID != project.ID {
			t.Errorf("ProjectID = %q, want %q", camp.ProjectID, project.ID)
		}
		if camp.Status != campaigns.StatusScheduled {
			t.Errorf("Status = %q, want %q", camp.Status, campaigns.StatusScheduled)
		}
	})

	t.Run("GetCampaignByID", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		camp, err := svc.GetCampaignByID(ctx, campaignID)
		if err != nil {
			t.Fatalf("GetCampaignByID: %v", err)
		}
		if camp.ID != campaignID {
			t.Errorf("ID = %q, want %q", camp.ID, campaignID)
		}
		if camp.Name != "Test Campaign" {
			t.Errorf("Name = %q, want %q", camp.Name, "Test Campaign")
		}
	})

	t.Run("GetCampaignsByProjectID", func(t *testing.T) {
		// Create a second campaign.
		if _, err := svc.CreateCampaign(ctx, dbwrite.CreateCampaignParams{
			ID:               campID2,
			Name:             "Second Campaign",
			ProjectID:        project.ID,
			NotificationData: map[string]any{"title": "Hi"},
			ScheduledTime:    postgres.NewTimestamptz(futureTime),
			Status:           campaigns.StatusScheduled,
		}); err != nil {
			t.Fatalf("CreateCampaign (second): %v", err)
		}

		list, err := svc.GetCampaignsByProjectID(ctx, project.ID)
		if err != nil {
			t.Fatalf("GetCampaignsByProjectID: %v", err)
		}
		if len(list) < 2 {
			t.Fatalf("expected at least 2 campaigns, got %d", len(list))
		}
	})

	t.Run("GetCampaignByIDAndProjectID", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		camp, err := svc.GetCampaignByIDAndProjectID(ctx, campaignID, project.ID)
		if err != nil {
			t.Fatalf("GetCampaignByIDAndProjectID: %v", err)
		}
		if camp.ID != campaignID {
			t.Errorf("ID = %q, want %q", camp.ID, campaignID)
		}
		if camp.ProjectID != project.ID {
			t.Errorf("ProjectID = %q, want %q", camp.ProjectID, project.ID)
		}
	})

	t.Run("UpdateCampaignStatus", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		err := svc.UpdateCampaignStatus(ctx, campaignID, campaigns.StatusInProgress)
		if err != nil {
			t.Fatalf("UpdateCampaignStatus: %v", err)
		}

		camp, err := svc.GetCampaignByID(ctx, campaignID)
		if err != nil {
			t.Fatalf("GetCampaignByID after status update: %v", err)
		}
		if camp.Status != campaigns.StatusInProgress {
			t.Errorf("Status = %q, want %q", camp.Status, campaigns.StatusInProgress)
		}
	})

	t.Run("UpdateCampaign", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		if err := svc.UpdateCampaignStatus(ctx, campaignID, campaigns.StatusScheduled); err != nil {
			t.Fatalf("UpdateCampaignStatus: %v", err)
		}
		// The nil producer panics if an update that sends no time publishes the campaign.
		if _, err := svc.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
			ID:               campaignID,
			ProjectID:        project.ID,
			NotificationData: `{"title": "Updated"}`,
		}); err != nil {
			t.Fatalf("UpdateCampaign (notification): %v", err)
		}
		if _, err := svc.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
			ID:            campaignID,
			ProjectID:     project.ID,
			Name:          "Updated Campaign",
			ScheduledTime: postgres.NewTimestamptz(time.Now().Add(48 * time.Hour)),
		}); err != nil {
			t.Fatalf("UpdateCampaign (name): %v", err)
		}

		// An update keeps what it leaves empty.
		camp, err := svc.GetCampaignByID(ctx, campaignID)
		if err != nil {
			t.Fatalf("GetCampaignByID after update: %v", err)
		}
		if camp.Name != "Updated Campaign" {
			t.Errorf("Name = %q, want %q", camp.Name, "Updated Campaign")
		}
		if camp.NotificationData["title"] != "Updated" {
			t.Errorf("NotificationData = %v, want the title %q", camp.NotificationData, "Updated")
		}
	})

	t.Run("UpdateCampaign while it is being sent", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		if _, err := db.PgW.Exec(ctx, "update campaigns set status = 'in-progress', start_time = now() where id = $1", campaignID); err != nil {
			t.Fatalf("claim: %v", err)
		}
		edit := dbwrite.UpdateCampaignParams{
			ID:            campaignID,
			ProjectID:     project.ID,
			ScheduledTime: postgres.NewTimestamptz(time.Now().Add(-time.Hour)),
		}
		if _, err := svc.UpdateCampaign(ctx, edit); !errors.Is(err, campaigns.ErrBeingSent) {
			t.Errorf("UpdateCampaign: %v, want %v", err, campaigns.ErrBeingSent)
		}
		unknown := edit
		unknown.ID = xid.New().String()
		if _, err := svc.UpdateCampaign(ctx, unknown); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("UpdateCampaign of an unknown campaign: %v, want %v", err, pgx.ErrNoRows)
		}

		// Its delivery failed, and a retry follows.
		if _, err := db.PgW.Exec(ctx, "update campaigns set start_time = null where id = $1", campaignID); err != nil {
			t.Fatalf("end of the claim: %v", err)
		}
		before, err := svc.GetCampaignByID(ctx, campaignID)
		if err != nil {
			t.Fatalf("GetCampaignByID: %v", err)
		}
		for _, tc := range []struct {
			name   string
			at     time.Time
			status string
		}{
			{"the same time", before.ScheduledTime.Time, campaigns.StatusInProgress},
			{"another time", before.ScheduledTime.Time.Add(time.Hour), campaigns.StatusScheduled},
		} {
			edit.ScheduledTime = postgres.NewTimestamptz(tc.at)
			// The nil producer panics if this starts a second delivery.
			camp, err := svc.UpdateCampaign(ctx, edit)
			if err != nil {
				t.Fatalf("UpdateCampaign to %s: %v", tc.name, err)
			}
			if camp.Status != tc.status {
				t.Errorf("Status after an edit to %s = %q, want %q", tc.name, camp.Status, tc.status)
			}
		}
	})

	t.Run("UpdateCampaign after it was sent", func(t *testing.T) {
		if campaignID == "" {
			t.Skip("skipping: CreateCampaign did not produce a campaign ID")
		}
		if err := svc.UpdateCampaignStatus(ctx, campaignID, campaigns.StatusComplete); err != nil {
			t.Fatalf("UpdateCampaignStatus: %v", err)
		}
		// The nil producer panics if this publishes the campaign again.
		if _, err := svc.UpdateCampaign(ctx, dbwrite.UpdateCampaignParams{
			ID:            campaignID,
			ProjectID:     project.ID,
			ScheduledTime: postgres.NewTimestamptz(time.Now().Add(-time.Hour)),
		}); err != nil {
			t.Fatalf("UpdateCampaign: %v", err)
		}
	})

	t.Run("GetScheduledCampaigns", func(t *testing.T) {
		// Insert directly via dbwrite to avoid sendCampaignToNATS (which
		// would panic with a nil producer for past-scheduled campaigns).
		pastCampID := xid.New().String()
		pastTime := time.Now().Add(-1 * time.Hour)
		if _, err := write.CreateCampaign(ctx, dbwrite.CreateCampaignParams{
			ID:               pastCampID,
			Name:             "Past Campaign",
			ProjectID:        project.ID,
			NotificationData: map[string]any{"title": "Past"},
			ScheduledTime:    postgres.NewTimestamptz(pastTime),
			Status:           campaigns.StatusScheduled,
		}); err != nil {
			t.Fatalf("CreateCampaign (past): %v", err)
		}

		// GetScheduledCampaigns returns campaigns with scheduled_time <= now()
		// and status = 'scheduled'.
		list, err := svc.GetScheduledCampaigns(ctx)
		if err != nil {
			t.Fatalf("GetScheduledCampaigns: %v", err)
		}

		found := false
		for _, c := range list {
			if c.ID == pastCampID {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected past campaign in scheduled campaigns list")
		}
	})

	t.Run("DeleteCampaign", func(t *testing.T) {
		// Create a disposable campaign for deletion.
		delCampID := xid.New().String()
		if _, err := svc.CreateCampaign(ctx, dbwrite.CreateCampaignParams{
			ID:               delCampID,
			Name:             "To Delete",
			ProjectID:        project.ID,
			NotificationData: map[string]any{"title": "Del"},
			ScheduledTime:    postgres.NewTimestamptz(futureTime),
			Status:           campaigns.StatusScheduled,
		}); err != nil {
			t.Fatalf("CreateCampaign (to delete): %v", err)
		}

		if err := svc.DeleteCampaign(ctx, delCampID, project.ID); err != nil {
			t.Fatalf("DeleteCampaign: %v", err)
		}

		if _, err := svc.GetCampaignByID(ctx, delCampID); err == nil {
			t.Fatal("expected error when getting deleted campaign, got nil")
		} else if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("expected pgx.ErrNoRows, got: %v", err)
		}
	})
}
