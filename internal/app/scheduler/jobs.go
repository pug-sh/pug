package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/cron/affiliates"
	"github.com/pug-sh/pug/internal/app/cron/alerts"
	"github.com/pug-sh/pug/internal/app/cron/billing"
	"github.com/pug-sh/pug/internal/app/cron/bursts"
	"github.com/pug-sh/pug/internal/app/cron/endpoints"
	"github.com/pug-sh/pug/internal/app/cron/erasure"
	"github.com/pug-sh/pug/internal/app/cron/expiredtokens"
	"github.com/pug-sh/pug/internal/app/cron/ideas"
	"github.com/pug-sh/pug/internal/app/cron/meter"
	"github.com/pug-sh/pug/internal/app/cron/notes"
	"github.com/pug-sh/pug/internal/app/cron/purge"
	"github.com/pug-sh/pug/internal/app/cron/recordings"
	"github.com/pug-sh/pug/internal/app/cron/releases"
	"github.com/pug-sh/pug/internal/app/cron/repairrollups"
	"github.com/pug-sh/pug/internal/app/cron/retention"
	"github.com/pug-sh/pug/internal/app/cron/selfanalytics"
	"github.com/pug-sh/pug/internal/app/cron/tiles"
	"github.com/pug-sh/pug/internal/app/cron/usage"
	"github.com/pug-sh/pug/internal/app/cron/weekly"
	"github.com/pug-sh/pug/internal/config"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	corebursts "github.com/pug-sh/pug/internal/core/bursts"
	corenotes "github.com/pug-sh/pug/internal/core/notes"
	coreretention "github.com/pug-sh/pug/internal/core/retention"
	coreselfanalytics "github.com/pug-sh/pug/internal/core/selfanalytics"
	"github.com/pug-sh/pug/internal/deps/endorsely"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

// settings say which jobs run. Each pass reads its own again.
type settings struct {
	UsageMetering config.DefaultOn `env:"PUG_USAGE_METERING_ENABLED,default=true"`
	TileRefresh   config.DefaultOn `env:"PUG_TILE_REFRESH_ENABLED,default=true"`
	IdeaTests     config.DefaultOn `env:"PUG_IDEA_TESTS_ENABLED,default=true"`

	Affiliates    endorsely.Config
	Alerts        corealerts.Kinds
	Billing       corebilling.Config
	Bursts        corebursts.Config
	Notes         corenotes.Config
	Releases      releases.Config
	Retention     coreretention.Config
	RollupRepair  repairrollups.Config
	SelfAnalytics coreselfanalytics.Config
	Storage       s3store.Config
}

type job struct {
	id    cron.Job
	every time.Duration
	run   func(context.Context) error
	off   string // why it doesn't run, empty when it does
}

// String is the job's name as its command has it.
func (j job) String() string { return strings.ReplaceAll(j.id.Name, "_", "-") }

// jobs is every job, in the order they start. Half of the storage or affiliate settings is an error, as on the server.
func jobs(ctx context.Context, cfg settings) ([]job, error) {
	storage, err := s3store.New(ctx, cfg.Storage)
	if err != nil {
		return nil, fmt.Errorf("replay storage: %w", err)
	}
	affiliateProgram, err := endorsely.New(cfg.Affiliates)
	if err != nil {
		return nil, fmt.Errorf("affiliate program: %w", err)
	}

	return []job{
		{cron.JobPurge, 5 * time.Minute, purge.Run, ""},
		{cron.JobErasure, 5 * time.Minute, erasure.Run, ""},
		{cron.JobExpiredTokens, 24 * time.Hour, expiredtokens.Run, ""},
		{cron.JobTiles, 5 * time.Minute, tiles.Run, unless(bool(cfg.TileRefresh), "PUG_TILE_REFRESH_ENABLED is false")},
		{cron.JobUsage, time.Hour, usage.Run, unless(bool(cfg.UsageMetering), "PUG_USAGE_METERING_ENABLED is false")},
		{cron.JobIdeas, time.Hour, ideas.Run, unless(bool(cfg.IdeaTests), "PUG_IDEA_TESTS_ENABLED is false")},
		{cron.JobEndpoints, 5 * time.Minute, endpoints.Run, ""},
		{cron.JobNotes, 5 * time.Minute, notes.Run, unless(cfg.Notes != corenotes.Config{}, "none of its PUG_*_NOTES_ENABLED is on")},
		{cron.JobBursts, 5 * time.Minute, bursts.Run, unless(cfg.Bursts.Enabled, "PUG_BURST_NOTES_ENABLED is off")},
		{cron.JobAlerts, 5 * time.Minute, alerts.Run, unless(cfg.Alerts != corealerts.Kinds{}, "none of its PUG_*_EMAILS_ENABLED is on")},
		{cron.JobWeekly, 15 * time.Minute, weekly.Run, unless(cfg.Alerts.WeekSummary, "PUG_WEEKLY_EMAILS_ENABLED is off")},
		{cron.JobReleases, 15 * time.Minute, releases.Run, unless(cfg.Releases.Enabled, "PUG_RELEASE_READER_ENABLED is off")},
		{cron.JobRetention, 24 * time.Hour, retention.Run, unless(cfg.Retention.Enabled || storage != nil, "PUG_RETENTION_ENABLED is off, and there is no replay storage")},
		{cron.JobRecordings, 5 * time.Minute, recordings.Run, unless(storage != nil, "no replay storage (PUG_RECORDINGS_S3_*)")},
		{cron.JobAffiliates, time.Hour, affiliates.Run, unless(affiliateProgram != nil, "PUG_ENDORSELY_* isn't set")},
		{cron.JobSelfAnalytics, 5 * time.Minute, selfanalytics.Run, unless(cfg.SelfAnalytics.ProjectID != "", "PUG_SELF_ANALYTICS_PROJECT_ID isn't set")},
		{cron.JobRepairRollups, time.Hour, repairrollups.Run, unless(cfg.RollupRepair.Enabled, "PUG_ROLLUP_REPAIR_ENABLED is off")},
		// After usage, whose counts it bills from.
		{cron.JobBillingReconcile, time.Hour, billing.Run, unless(cfg.Billing.Enabled, "PUG_BILLING_ENABLED is off")},
		{cron.JobBillingMeter, time.Hour, meter.Run, unless(cfg.Billing.Enabled, "PUG_BILLING_ENABLED is off")},
	}, nil
}

func unless(on bool, off string) string {
	if on {
		return ""
	}
	return off
}
