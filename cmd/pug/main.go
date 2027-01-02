package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	affiliatescron "github.com/pug-sh/pug/internal/app/cron/affiliates"
	alertscron "github.com/pug-sh/pug/internal/app/cron/alerts"
	burstscron "github.com/pug-sh/pug/internal/app/cron/bursts"
	endpointscron "github.com/pug-sh/pug/internal/app/cron/endpoints"
	erasurecron "github.com/pug-sh/pug/internal/app/cron/erasure"
	expiredtokenscron "github.com/pug-sh/pug/internal/app/cron/expiredtokens"
	ideascron "github.com/pug-sh/pug/internal/app/cron/ideas"
	notescron "github.com/pug-sh/pug/internal/app/cron/notes"
	purgecron "github.com/pug-sh/pug/internal/app/cron/purge"
	recordingscron "github.com/pug-sh/pug/internal/app/cron/recordings"
	releasescron "github.com/pug-sh/pug/internal/app/cron/releases"
	repairrollupscron "github.com/pug-sh/pug/internal/app/cron/repairrollups"
	retentioncron "github.com/pug-sh/pug/internal/app/cron/retention"
	selfanalyticscron "github.com/pug-sh/pug/internal/app/cron/selfanalytics"
	tilescron "github.com/pug-sh/pug/internal/app/cron/tiles"
	usagecron "github.com/pug-sh/pug/internal/app/cron/usage"
	weeklycron "github.com/pug-sh/pug/internal/app/cron/weekly"
	"github.com/pug-sh/pug/internal/app/migrate/clickhouse"
	migratenats "github.com/pug-sh/pug/internal/app/migrate/nats"
	"github.com/pug-sh/pug/internal/app/migrate/postgres"
	"github.com/pug-sh/pug/internal/app/scheduler"
	"github.com/pug-sh/pug/internal/app/seed"
	"github.com/pug-sh/pug/internal/app/server"
	demoworker "github.com/pug-sh/pug/internal/app/workers/demo"
	emailworker "github.com/pug-sh/pug/internal/app/workers/email"
	eventsworker "github.com/pug-sh/pug/internal/app/workers/events"
	"github.com/pug-sh/pug/internal/app/workers/profiles/alias"
	"github.com/pug-sh/pug/internal/app/workers/profiles/identify"
	"github.com/pug-sh/pug/internal/app/workers/profiles/upsert"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/fallback"
	"github.com/pug-sh/pug/internal/core/email/templates"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/dotenv"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	reset  = "\033[0m"
	cyan   = "\033[36m"
	green  = "\033[32m"
	yellow = "\033[33m"
	red    = "\033[31m"
	bold   = "\033[1m"
)

// run creates a signal-aware context, loads .env, and runs fn.
func run(fn func(ctx context.Context) error) func(cmd *cobra.Command, args []string) {
	return func(cmd *cobra.Command, args []string) {
		ctx, done := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer done()

		dotenv.LoadOrExit(ctx)

		if err := fn(ctx); err != nil {
			slog.ErrorContext(ctx, "fatal error", slogx.Error(err))
			os.Exit(1)
		}
	}
}

// runMigrate creates a signal-aware context, loads .env, reads --direction and --num flags,
// validates direction, and calls the appropriate up/down function.
func runMigrate(up, down func(ctx context.Context, num int) error) func(cmd *cobra.Command, args []string) {
	return func(cmd *cobra.Command, args []string) {
		ctx, done := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer done()

		dotenv.LoadOrExit(ctx)

		direction, _ := cmd.Flags().GetString("direction")
		num, _ := cmd.Flags().GetInt("num")

		var err error
		switch direction {
		case "up":
			err = up(ctx, num)
		case "down":
			err = down(ctx, num)
		default:
			slog.ErrorContext(ctx, "invalid migration direction, must be 'up' or 'down'", slog.String("direction", direction))
			os.Exit(1)
		}
		if err != nil {
			slog.ErrorContext(ctx, "migration error", slogx.Error(err))
			os.Exit(1)
		}
	}
}

// migrateStep is one store's migrate, as run by `pug migrate`.
type migrateStep struct {
	name string
	run  func(ctx context.Context) error
}

// migrateAllSteps is the order `pug migrate` applies the stores in. It only migrates up: NATS has
// no down, so rolling back stays with the per-store commands.
var migrateAllSteps = []migrateStep{
	{name: "postgres", run: func(ctx context.Context) error { return postgres.Up(ctx, 0) }},
	{name: "nats", run: migratenats.Run},
	{name: "clickhouse", run: func(ctx context.Context) error { return clickhouse.Up(ctx, 0) }},
}

// runMigrateSteps runs the steps in order and stops at the first one that fails.
func runMigrateSteps(ctx context.Context, steps []migrateStep) error {
	for _, step := range steps {
		slog.InfoContext(ctx, "migrating", slog.String("store", step.name))
		if err := step.run(ctx); err != nil {
			return fmt.Errorf("migrate %s: %w", step.name, err)
		}
	}
	return nil
}

func emailDevStatus(ctx context.Context) (bool, string) {
	if os.Getenv("PUG_DASHBOARD_BASE_URL") == "" {
		return false, "disabled (missing PUG_DASHBOARD_BASE_URL)"
	}
	if os.Getenv("PUG_EMAIL_FROM") == "" {
		return false, "disabled (missing PUG_EMAIL_FROM)"
	}

	// Read as the worker reads it: a value the worker refuses stops it at
	// startup, and with it the rest of pug dev.
	provider, err := fallback.SelectedProvider(ctx)
	if err != nil {
		return false, fmt.Sprintf("disabled (%v)", err)
	}

	switch provider {
	case fallback.ProviderResend:
		if os.Getenv("PUG_RESEND_API_KEY") == "" {
			return false, "disabled (missing PUG_RESEND_API_KEY for resend)"
		}
		return true, "email"
	case fallback.ProviderSES:
		// The provider needs this one even when AWS_REGION is set.
		if os.Getenv("PUG_SES_REGION") == "" {
			return false, "disabled (missing PUG_SES_REGION for ses)"
		}
		return true, "email"
	case fallback.ProviderCloudflare:
		// Blank counts as missing, as the provider reads it.
		if strings.TrimSpace(os.Getenv("PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID")) == "" {
			return false, "disabled (missing PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID for cloudflare)"
		}
		if strings.TrimSpace(os.Getenv("PUG_CLOUDFLARE_EMAIL_API_TOKEN")) == "" {
			return false, "disabled (missing PUG_CLOUDFLARE_EMAIL_API_TOKEN for cloudflare)"
		}
		return true, "email"
	default:
		return false, fmt.Sprintf("disabled (unsupported provider %q)", provider)
	}
}

var rootCmd = &cobra.Command{
	Use:   "pug",
	Short: "Pug is a unified command line tool for managing the Pug application",
}

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the Pug server",
	Run:   run(server.Run),
}

var workerCmd = &cobra.Command{
	Use:   "worker",
	Short: "Worker related commands",
}

var profileCmd = &cobra.Command{
	Use:   "profile",
	Short: "Profile worker related commands",
}

var profileIdentifyCmd = &cobra.Command{
	Use:   "identify",
	Short: "Start the profile identify worker",
	Run:   run(identify.Run),
}

var profileAliasCmd = &cobra.Command{
	Use:   "alias",
	Short: "Start the profile alias worker",
	Run:   run(alias.Run),
}

var profileUpsertCmd = &cobra.Command{
	Use:   "upsert",
	Short: "Start the profile upsert worker",
	Run:   run(upsert.Run),
}

var eventsCmd = &cobra.Command{
	Use:   "events",
	Short: "Start the events worker",
	Run:   run(eventsworker.Run),
}

var demoWorkerCmd = &cobra.Command{
	Use:   "demo",
	Short: "Build the demo project, or bring it up to now, and go on with its live traffic",
	Run:   run(demoworker.Run),
}

var emailCmd = &cobra.Command{
	Use:   "email",
	Short: "Start the transactional email worker",
	Run:   run(emailworker.Run),
}

var schedulerCmd = &cobra.Command{
	Use:   "scheduler",
	Short: "Run every scheduled job that is on, each when it is due",
	Args:  cobra.NoArgs,
	Run:   run(scheduler.Run),
}

// Scheduled jobs. Unlike `pug worker`, these run once and exit, non-zero when
// the pass failed, which is a k8s CronJob's only success signal.
var cronCmd = &cobra.Command{
	Use:   "cron",
	Short: "Run a scheduled job once and exit",
}

var cronUsageCmd = &cobra.Command{
	Use:   "usage",
	Short: "Run an event usage metering pass",
	Run:   run(usagecron.Run),
}

var cronPurgeCmd = &cobra.Command{
	Use:   "purge",
	Short: "Run a pass erasing deleted projects",
	Run:   run(purgecron.Run),
}

var cronErasureCmd = &cobra.Command{
	Use:   "erasure",
	Short: "Run a pass carrying out data erasure requests",
	Args:  cobra.NoArgs,
	Run:   run(erasurecron.Run),
}

var cronExpiredTokensCmd = &cobra.Command{
	Use:   "expired-tokens",
	Short: "Delete expired refresh and email-action tokens",
	Args:  cobra.NoArgs,
	Run:   run(expiredtokenscron.Run),
}

var cronAffiliatesCmd = &cobra.Command{
	Use:   "affiliates",
	Short: "Report new affiliate leads and payments to Endorsely",
	Args:  cobra.NoArgs,
	Run:   run(affiliatescron.Run),
}

var cronBurstsCmd = &cobra.Command{
	Use:   "bursts",
	Short: "Run a burst-notes pass; with PUG_BURST_NOTES_ENABLED off it only logs what it would note",
	Args:  cobra.NoArgs,
	Run:   run(burstscron.Run),
}

var cronNotesCmd = &cobra.Command{
	Use:   "notes",
	Short: "Run a notes pass; each source of notes switched off only logs what it would note",
	Args:  cobra.NoArgs,
	Run:   run(notescron.Run),
}

var cronAlertsCmd = &cobra.Command{
	Use:   "alerts",
	Short: "Run a pass of alert emails; of a kind whose setting is off it only logs what it would email",
	Args:  cobra.NoArgs,
	Run:   run(alertscron.Run),
}

var cronWeeklyCmd = &cobra.Command{
	Use:   "weekly",
	Short: "Work out last week for the weekly email; with PUG_WEEKLY_EMAILS_ENABLED off it does nothing",
	Args:  cobra.NoArgs,
	Run:   run(weeklycron.Run),
}

var cronReleasesCmd = &cobra.Command{
	Use:   "releases",
	Short: "Run a pass that looks for new versions of projects' websites and apps; with PUG_RELEASE_READER_ENABLED off it does nothing",
	Args:  cobra.NoArgs,
	Run:   run(releasescron.Run),
}

var cronIdeasCmd = &cobra.Command{
	Use:   "ideas",
	Short: "Run a pass that tests every project's ideas on what people did",
	Args:  cobra.NoArgs,
	Run:   run(ideascron.Run),
}

var cronRetentionCmd = &cobra.Command{
	Use:   "retention",
	Short: "Delete recordings and events past their org's lengths; with PUG_RETENTION_ENABLED off it only logs the events",
	Run:   run(retentioncron.Run),
}

var cronTilesCmd = &cobra.Command{
	Use:   "tiles",
	Short: "Run a pass keeping slow dashboard tiles' stored answers recent",
	Args:  cobra.NoArgs,
	Run:   run(tilescron.Run),
}

var cronRepairRollupsCmd = &cobra.Command{
	Use:   "repair-rollups",
	Short: "Correct the event rollups where they count wrong; with PUG_ROLLUP_REPAIR_ENABLED off it does nothing",
	Args:  cobra.NoArgs,
	Run:   run(repairrollupscron.Run),
}

var cronSelfAnalyticsCmd = &cobra.Command{
	Use:   "self-analytics",
	Short: "Tell one of this server's projects about pug's customers; with PUG_SELF_ANALYTICS_PROJECT_ID empty it does nothing",
	Args:  cobra.NoArgs,
	Run:   run(selfanalyticscron.Run),
}

var cronEndpointsCmd = &cobra.Command{
	Use:   "endpoints",
	Short: "Call the proxies on customers' own sites, and have people emailed when one begins to work, stops or works again",
	Args:  cobra.NoArgs,
	Run:   run(endpointscron.Run),
}

var cronRecordingsCmd = &cobra.Command{
	Use:   "recordings",
	Short: "Run a pass saving uploaded session replay chunks; without file storage it does nothing",
	Args:  cobra.NoArgs,
	Run:   run(recordingscron.Run),
}

var (
	emailPreviewText bool
	emailPreviewOut  string
)

// emailToolCmd is a top-level group distinct from `worker email`.
var emailToolCmd = &cobra.Command{
	Use:   "email",
	Short: "Email tooling",
}

var emailPreviewCmd = &cobra.Command{
	Use:   "preview <magic_link|invite|traffic_gap|traffic_source|week_summary|week_summary_fewer|proxy_ready|proxy_stopped|proxy_works_again|name_ready|name_stopped|name_works_again>",
	Short: "Render an email to HTML (or --text) for preview",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dotenv.LoadOrExit(cmd.Context())

		dashboardURL := os.Getenv("PUG_DASHBOARD_BASE_URL")
		if dashboardURL == "" {
			dashboardURL = "https://app.pug.sh"
		}
		brand := coreemail.Brand{
			ProductName:  templates.ProductName,
			LogoURL:      os.Getenv("PUG_EMAIL_LOGO_URL"),
			DashboardURL: strings.TrimRight(dashboardURL, "/"),
		}
		r := coreemail.NewRenderer(brand)
		sampleLink := brand.DashboardURL + "/magic-link?token=sample-token-1234567890"

		html, text, err := renderEmailPreview(cmd.Context(), r, args[0], sampleLink)
		if err != nil {
			return err
		}

		out := html
		if emailPreviewText {
			out = text
		}
		if emailPreviewOut != "" {
			return os.WriteFile(emailPreviewOut, []byte(out), 0o600)
		}
		_, err = os.Stdout.WriteString(out)
		return err
	},
}

// renderEmailPreview dispatches to the renderer for the named email kind. It is
// kept separate from the cobra wiring so the mapping from kind to
// renderer is unit-testable.
func renderEmailPreview(ctx context.Context, r *coreemail.Renderer, kind, sampleLink string) (html, text string, err error) {
	switch kind {
	case "magic_link":
		_, html, text, err = r.MagicLink(ctx, "", sampleLink)
		return html, text, err
	case "invite":
		_, html, text, err = r.Invite(ctx, "", "Acme Inc", coreemail.Inviter{Name: "Alice", Email: "alice@example.com"}, sampleLink)
		return html, text, err
	case "traffic_gap":
		return r.TrafficGap(ctx, coreemail.TrafficGapAlert{
			ProjectName:             "Acme Web",
			UsualDailyVisitorCount:  60,
			FirstWindowVisitorCount: 3,
			DailyVisitorCounts:      []int64{58, 64, 71, 66, 49, 41, 60, 63, 69, 74, 67, 52, 3, 0},
			FirstDay:                time.Date(2026, time.March, 2, 10, 0, 0, 0, time.UTC),
			LastVisitorTime:         time.Date(2026, time.March, 14, 14, 0, 0, 0, time.UTC),
			ReleaseName:             "example.com",
			ReleaseTime:             time.Date(2026, time.March, 14, 13, 45, 0, 0, time.UTC),
			ChartURL:                sampleLink,
			UnsubscribeURL:          sampleLink,
		})
	case "traffic_source":
		since := time.Date(2026, time.March, 14, 14, 0, 0, 0, time.UTC)
		return r.TrafficSource(ctx, coreemail.TrafficSourceAlert{
			ProjectName:         "Acme Web",
			Domain:              "news.ycombinator.com",
			VisitorCount:        27,
			Since:               since,
			AsOf:                since.Add(2 * time.Hour),
			DayCount:            1,
			LandingPath:         "/launch",
			LandingVisitorCount: 20,
			Goals:               []coreemail.GoalCount{{Name: "Sign up", VisitorCount: 3}},
			Chart: coreemail.SourceChart{
				ColumnLength: 30 * time.Minute,
				Visitors:     []int64{0, 0, 0, 0, 0, 0, 0, 0, 4, 6, 8, 9},
				Others:       []int64{1, 2, 1, 2, 3, 1, 2, 2, 1, 2, 3, 2},
			},
			ChartURL:       sampleLink,
			UnsubscribeURL: sampleLink,
		})
	case "week_summary", "week_summary_fewer":
		sample := sampleWeek
		if kind == "week_summary_fewer" {
			sample = sampleFewerWeek
		}
		var week findingsv1.WeekSummary
		if err := protojson.Unmarshal([]byte(sample), &week); err != nil {
			return "", "", fmt.Errorf("read the sample week: %w", err)
		}
		return r.WeekSummary(ctx, coreemail.NewWeekSummary("Acme Web", &week, time.UTC, sampleLink, sampleLink))
	case "proxy_ready", "proxy_stopped", "proxy_works_again", "name_ready", "name_stopped", "name_works_again":
		of, news, _ := strings.Cut(kind, "_")
		sample := emailworkerv1.EndpointNewsPayload_builder{
			ProjectName: proto.String("Acme Web"), Address: proto.String("www.example.com/data"), Problem: proto.String("unreachable"),
			News: map[string]emailworkerv1.EndpointNews{
				"ready":       emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY,
				"stopped":     emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED,
				"works_again": emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN,
			}[news].Enum(),
			StopTime: timestamppb.New(time.Date(2026, time.March, 14, 14, 2, 0, 0, time.UTC)),
		}
		if of == "name" {
			sample.Address, sample.Problem = proto.String("data.example.com"), proto.String("no_record")
			sample.Target = proto.String("85jcqi7v37.names.example.net")
		}
		return r.EndpointNews(ctx, coreemail.NewEndpointNews(sample.Build(), time.UTC, sampleLink))
	default:
		return "", "", fmt.Errorf("unknown email %q (want magic_link|invite|traffic_gap|traffic_source|week_summary|week_summary_fewer|proxy_ready|proxy_stopped|proxy_works_again|name_ready|name_stopped|name_works_again)", kind)
	}
}

var devCmd = &cobra.Command{
	Use:     "dev",
	Aliases: []string{"start"},
	Short:   "Start the Pug server and workers",
	Run: run(func(sigCtx context.Context) error {
		// `pug dev` runs every worker in one local process; the health/readiness
		// endpoints are for orchestrated deployments, so force them off here to
		// avoid binding an unneeded listener in local dev.
		if err := os.Setenv(natsworker.HealthAddrEnv, "off"); err != nil {
			slog.WarnContext(sigCtx, "failed to disable worker health endpoint for dev",
				slog.String("env", natsworker.HealthAddrEnv), slogx.Error(err))
		}
		// No load balancer routes to a local server, so Ctrl+C needn't wait out a drain.
		if err := os.Setenv("PUG_SERVER_DRAIN_DELAY", "0s"); err != nil {
			slog.WarnContext(sigCtx, "failed to disable the server drain delay for dev", slogx.Error(err))
		}

		var profilesCfg coreprofiles.Config
		if err := envconfig.Process(sigCtx, &profilesCfg); err != nil {
			return fmt.Errorf("profiles settings: %w", err)
		}

		port := os.Getenv("PUG_SERVER_PORT")
		if port == "" {
			port = "3000"
		}

		fmt.Println()
		fmt.Println(cyan + bold + "8b,dPPYba,  88       88  ,adPPYb,d8" + reset)
		fmt.Println(cyan + "88P'    \"8a 88       88 a8\"    `Y88" + reset)
		fmt.Println(cyan + "88       d8 88       88 8b       88" + reset)
		fmt.Println(cyan + "88b,   ,a8\" \"8a,   ,a88 \"8a,   ,d88" + reset)
		fmt.Println(cyan + "88`YbbdP\"'   `\"YbbdP'Y8  `\"YbbdP\"Y8" + reset)
		fmt.Println(cyan + "88                       aa,    ,88" + reset)
		fmt.Println(cyan + "88                        \"Y8bbdP\"" + reset)
		fmt.Println()

		fmt.Println(bold+"Server:"+reset, green+"http://localhost:"+port+reset)
		fmt.Println()

		printInfrastructure(sigCtx)

		fmt.Println(bold + "Workers:" + reset)
		if profilesCfg.Enabled {
			fmt.Println("  "+yellow+"Profiles:"+reset, "identify, alias, upsert")
		} else {
			fmt.Println("  "+yellow+"Profiles:"+reset, "disabled (PUG_PROFILES_ENABLED is false)")
		}
		fmt.Println("  "+yellow+"Events:"+reset, "events")
		emailEnabled, emailStatus := emailDevStatus(sigCtx)
		fmt.Println("  "+yellow+"Email:"+reset, emailStatus)
		demoEnabled := demoworker.Enabled(sigCtx)
		if demoEnabled {
			fmt.Println("  "+yellow+"Demo:"+reset, "live traffic for the demo project (built on the first run)")
		} else {
			fmt.Println("  "+yellow+"Demo:"+reset, "disabled (set PUG_DEMO_ENABLED=true to enable)")
		}
		fmt.Println()

		// Without them usage reads back as "never metered", deleted projects keep their
		// data, erasure requests stay pending and recordings never show up.
		fmt.Println(bold+"Jobs:"+reset, "not started here; run", cyan+"pug scheduler"+reset, "beside this, or", cyan+"pug cron <job>"+reset, "for one pass")
		fmt.Println()

		fmt.Println(green + "  Press Ctrl+C to stop" + reset)
		fmt.Println()

		// Ahead of every part, so that telemetry ends with the process and not with the first part that sets it up.
		closeOtel, err := telemetry.SetupSDK(sigCtx)
		if err != nil {
			return err
		}
		defer telemetry.ShutdownOnExit(sigCtx, closeOtel)

		if !emailEnabled && os.Getenv("PUG_EMAIL_FROM") != "" {
			slog.WarnContext(sigCtx, "the email worker isn't started, so nobody gets sign-in links or invites", slog.String("reason", emailStatus))
		}

		g, ctx := errgroup.WithContext(sigCtx)
		g.Go(func() error { return eventsworker.Run(ctx) })
		if emailEnabled {
			g.Go(func() error { return emailworker.Run(ctx) })
		}
		if demoEnabled {
			g.Go(func() error { return demoworker.Run(ctx) })
		}
		if profilesCfg.Enabled {
			g.Go(func() error { return identify.Run(ctx) })
			g.Go(func() error { return alias.Run(ctx) })
			g.Go(func() error { return upsert.Run(ctx) })
		}
		g.Go(func() error { return server.Run(ctx) })

		if err := g.Wait(); err != nil {
			slog.ErrorContext(sigCtx, "component stopped", slogx.Error(err))
			if sigCtx.Err() == nil {
				return err
			}
		}

		slog.InfoContext(sigCtx, "Shutting down...")
		return nil
	}),
}

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run the Postgres, NATS and ClickHouse migrations",
	Long: "Runs `pug postgres migrate`, `pug nats migrate` and `pug clickhouse migrate` in that order,\n" +
		"migrating up, and stops at the first one that fails. Use the per-store commands to roll back.",
	Args: cobra.NoArgs,
	Run:  run(func(ctx context.Context) error { return runMigrateSteps(ctx, migrateAllSteps) }),
}

var postgresMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run database migrations for postgres",
	Run:   runMigrate(postgres.Up, postgres.Down),
}

var natsMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Initialize NATS streams and consumers",
	Run:   run(migratenats.Run),
}

var clickhouseMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run database migrations for clickhouse",
	Run:   runMigrate(clickhouse.Up, clickhouse.Down),
}

var seedCmd = &cobra.Command{
	Use:   "seed",
	Short: "Reset the databases and build the demo project",
	Long: "Resets Postgres and ClickHouse, then builds the demo as `pug worker demo`\n" +
		"does: its account, boards and goals, the last months of its shop, and the\n" +
		"notes that pug would have written about them.\n\n" +
		"With --no-reset nothing is deleted. The demo is brought up to now, or\n" +
		"built if there is none that follows the script, beside an older one.",
	Run: func(cmd *cobra.Command, args []string) {
		ctx, done := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer done()

		dotenv.LoadOrExit(ctx)

		months, _ := cmd.Flags().GetInt("months")
		noReset, _ := cmd.Flags().GetBool("no-reset")

		if err := seed.Run(ctx, seed.Options{Months: months, NoReset: noReset}); err != nil {
			slog.ErrorContext(ctx, "seed error", slogx.Error(err))
			os.Exit(1)
		}
	},
}

func init() {
	profileCmd.AddCommand(profileIdentifyCmd)
	profileCmd.AddCommand(profileAliasCmd)
	profileCmd.AddCommand(profileUpsertCmd)
	workerCmd.AddCommand(profileCmd)
	workerCmd.AddCommand(eventsCmd)
	workerCmd.AddCommand(emailCmd)
	workerCmd.AddCommand(demoWorkerCmd)

	cronCmd.AddCommand(cronUsageCmd)
	cronCmd.AddCommand(cronPurgeCmd)
	cronCmd.AddCommand(cronErasureCmd)
	cronCmd.AddCommand(cronRetentionCmd)
	cronCmd.AddCommand(cronExpiredTokensCmd)
	cronCmd.AddCommand(cronAffiliatesCmd)
	cronCmd.AddCommand(cronTilesCmd)
	cronCmd.AddCommand(cronBurstsCmd)
	cronCmd.AddCommand(cronNotesCmd)
	cronCmd.AddCommand(cronAlertsCmd)
	cronCmd.AddCommand(cronWeeklyCmd)
	cronCmd.AddCommand(cronReleasesCmd)
	cronCmd.AddCommand(cronIdeasCmd)
	cronCmd.AddCommand(cronRecordingsCmd)
	cronCmd.AddCommand(cronSelfAnalyticsCmd)
	cronCmd.AddCommand(cronRepairRollupsCmd)
	cronCmd.AddCommand(cronEndpointsCmd)
	rootCmd.AddCommand(cronCmd)
	rootCmd.AddCommand(schedulerCmd)

	rootCmd.AddCommand(affiliatesCmd)
	rootCmd.AddCommand(billingCmd)
	rootCmd.AddCommand(domainsCmd)
	rootCmd.AddCommand(eventsToolCmd)
	rootCmd.AddCommand(profilesToolCmd)
	rootCmd.AddCommand(projectsCmd)
	rootCmd.AddCommand(customersCmd)
	rootCmd.AddCommand(newAppsCmd())
	rootCmd.AddCommand(retentionCmd)
	rootCmd.AddCommand(serverCmd)
	rootCmd.AddCommand(workerCmd)
	rootCmd.AddCommand(devCmd)
	rootCmd.AddCommand(migrateCmd)

	seedCmd.Flags().Int("months", 2, "how many months of history a new demo gets, 1 to 6")
	seedCmd.Flags().Bool("no-reset", false, "keep the databases, and only bring the demo up to now")
	rootCmd.AddCommand(seedCmd)

	emailPreviewCmd.Flags().BoolVar(&emailPreviewText, "text", false, "render the plaintext twin instead of HTML")
	emailPreviewCmd.Flags().StringVar(&emailPreviewOut, "out", "", "write output to a file instead of stdout")
	emailToolCmd.AddCommand(emailPreviewCmd)
	rootCmd.AddCommand(emailToolCmd)

	postgresMigrateCmd.Flags().StringP("direction", "d", "up", "can be any of 'up' or 'down' (default: up)")
	postgresMigrateCmd.Flags().IntP("num", "n", 0, "number of migrations to apply")

	postgresCmd := &cobra.Command{
		Use:   "postgres",
		Short: "PostgreSQL related commands",
	}
	postgresCmd.AddCommand(postgresMigrateCmd)

	natsCmd := &cobra.Command{
		Use:   "nats",
		Short: "NATS related commands",
	}
	natsCmd.AddCommand(natsMigrateCmd)

	clickhouseMigrateCmd.Flags().StringP("direction", "d", "up", "can be any of 'up' or 'down' (default: up)")
	clickhouseMigrateCmd.Flags().IntP("num", "n", 0, "number of migrations to apply")

	clickhouseCmd := &cobra.Command{
		Use:   "clickhouse",
		Short: "ClickHouse related commands",
	}
	clickhouseCmd.AddCommand(clickhouseMigrateCmd)
	clickhouseCmd.AddCommand(newRebuildRollupCmd())
	clickhouseCmd.AddCommand(newRepairRollupsCmd())

	rootCmd.AddCommand(postgresCmd)
	rootCmd.AddCommand(natsCmd)
	rootCmd.AddCommand(clickhouseCmd)
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		os.Exit(1)
	}
}
