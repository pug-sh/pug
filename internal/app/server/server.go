package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/grpcreflect"
	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/server/mcp"
	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	alertsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/alerts"
	annotationsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/annotations"
	appverificationrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/appverification"
	audiencesrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/audiences"
	billingrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/billing"
	"github.com/pug-sh/pug/internal/app/server/rpc/dashboard/customers"
	dashboardsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/dashboards"
	endpointsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/endpoints"
	ideasrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/ideas"
	insightsharesrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/insightshares"
	mcpgrantsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/mcpgrants"
	orgsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/orgs"
	"github.com/pug-sh/pug/internal/app/server/rpc/dashboard/projects"
	recordingsrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/recordings"
	trackinghealthrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/trackinghealth"
	"github.com/pug-sh/pug/internal/app/server/rpc/dashboard/usage"
	"github.com/pug-sh/pug/internal/app/server/rpc/public/auth"
	publicdashboardsrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/dashboards"
	protocolrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/protocol"
	eventsrpc "github.com/pug-sh/pug/internal/app/server/rpc/sdk/events"
	sdkprofilesrpc "github.com/pug-sh/pug/internal/app/server/rpc/sdk/profiles"
	sdkrecordingsrpc "github.com/pug-sh/pug/internal/app/server/rpc/sdk/recordings"
	activityrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/activity"
	sharedalertsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/alerts"
	sharedannotationsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/annotations"
	shareddashboardsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/dashboards"
	findingsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/findings"
	goalsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/goals"
	sharedideasrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/ideas"
	"github.com/pug-sh/pug/internal/app/server/rpc/shared/insights"
	sharedprofilesrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/profiles"
	sharedprojectsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/projects"
	savedeventsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/savedevents"
	sharedtrackinghealthrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/trackinghealth"
	"github.com/pug-sh/pug/internal/app/server/unsubscribe"
	"github.com/pug-sh/pug/internal/app/server/webhook"
	"github.com/pug-sh/pug/internal/cookieless"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/appverification"
	coreaudiences "github.com/pug-sh/pug/internal/core/audiences"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/billing/meter"
	"github.com/pug-sh/pug/internal/core/billing/subscription"
	corecustomers "github.com/pug-sh/pug/internal/core/customers"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreinsightshares "github.com/pug-sh/pug/internal/core/insightshares"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	coreprojects "github.com/pug-sh/pug/internal/core/projects"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/core/recordings/eligibility"
	corereleases "github.com/pug-sh/pug/internal/core/releases"
	coresavedevents "github.com/pug-sh/pug/internal/core/savedevents"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	"github.com/pug-sh/pug/internal/core/weeksummary"
	"github.com/pug-sh/pug/internal/crawler"
	"github.com/pug-sh/pug/internal/crawlerips"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/alerts/v1/alertsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1/annotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/appverification/v1/appverificationv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1/audiencesv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/billing/v1/billingv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/customers/v1/customersv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1/dashboardsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/endpoints/v1/endpointsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1/ideasv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1/insightsharesv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/mcpgrants/v1/mcpgrantsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1/orgsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/projects/v1/projectsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/recordings/v1/recordingsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1/trackinghealthv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/usage/v1/usagev1connect"
	"github.com/pug-sh/pug/internal/gen/proto/public/auth/v1/authv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1/publicdashboardsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1/endpointv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1/protocolv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1/sdkprofilesv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1/sdkrecordingsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1/sharedalertsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1/shareddashboardsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1/goalsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1/sharedideasv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/projects/v1/sharedprojectsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1/savedeventsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/httpx"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/useragent"
	"github.com/pug-sh/pug/internal/version"
)

func Run(ctx context.Context) error {
	d, err := newDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close(ctx)

	return start(ctx, d)
}

// newInsightsExecutor is what runs this server's queries for insights, findings, goals, filter pickers and lists of people
// by event.
func newInsightsExecutor(ctx context.Context, d *deps) *coreinsights.Executor {
	return coreinsights.NewExecutor(d.ch,
		coreinsights.WithRollup30m(coreinsights.Rollup30mUsable(ctx, d.ch, d.insights)),
		coreinsights.WithMaxMemoryUsage(d.insights.MaxMemoryUsage),
		// Half of this server's connections, so that no single project can take them all.
		coreinsights.WithProjectShare(d.ch.Stats().MaxOpenConns/2))
}

func start(ctx context.Context, d *deps) error {
	queriesRo := dbread.New(d.pgRo)

	projectsRepo := coreprojects.NewRepo(queriesRo, d.redis.Unwrap())
	projectsSvc := coreprojects.NewService(d.pgRo, d.pgW, projectsRepo)
	dashboardsSvc := coredashboards.NewService(d.pgRo, d.pgW)
	sso, err := newSSO(ctx)
	if err != nil {
		return err
	}
	if sso.cipher == nil {
		warnStrandedSSOConnections(ctx, queriesRo.HasSSOConnections)
	}
	turnstileVerifier, err := newTurnstile(ctx)
	if err != nil {
		return err
	}
	mcpOAuth, err := newMCPOAuth(ctx, d.pgW)
	if err != nil {
		return err
	}
	selfAnalytics, err := newSelfAnalytics(ctx, d)
	if err != nil {
		return err
	}
	defer selfAnalytics.Close(ctx)
	affiliateProgram, err := newAffiliates(ctx, d.pgW)
	if err != nil {
		return fmt.Errorf("affiliates: %w", err)
	}
	warnStalledDeletions(ctx, queriesRo.HasStalledProjectDeletions)
	warnStalledErasures(ctx, queriesRo.HasStalledEraseRequests)
	orgsSvc := coreorgs.NewServiceWithRoleCache(d.pgRo, d.pgW, d.nats, d.redis.Unwrap()).WithSSOConnections(sso.cipher, sso.checkIssuer)
	insightsExecutor := newInsightsExecutor(ctx, d)
	savedEventsSvc := coresavedevents.NewService(d.pgW, insightsExecutor)
	insightsSvc := coreinsights.NewService(insightsExecutor, d.redis.Unwrap(), coreinsights.WithSavedEvents(savedEventsSvc))
	shareGate, err := sharelinks.NewGate(d.jwtKey, d.redis.Unwrap(), time.Now)
	if err != nil {
		return err
	}

	handlerOpts := pogrpc.HandlerOptions(d.otelInterceptor, d.authz, orgsSvc)

	dashboardMW := authn.NewMiddleware(pogrpc.WithJWTAuth(d.jwtKey, queriesRo))
	sdkMW := authn.NewMiddleware(pogrpc.WithSDKAuth(projectsRepo))
	sharedMW := authn.NewMiddleware(pogrpc.WithDualAuth(d.jwtKey, queriesRo, projectsRepo, mcpOAuth.Grants))

	// Public
	authServer, err := auth.NewServer(ctx, d.pgRo, d.pgW, d.jwtKey, d.nats, d.demoEnabled, sso.cipher, sso.client, turnstileVerifier, affiliateProgram)
	if err != nil {
		return fmt.Errorf("auth server: %w", err)
	}
	// The likeliest demo misconfig is the server pod missing the flag the worker has,
	// and DemoSignIn's Unavailable leaves no server-side breadcrumb.
	slog.InfoContext(ctx, "demo sign-in", slog.Bool("enabled", d.demoEnabled))
	authPath, authHandler := authv1connect.NewAuthServiceHandler(authServer, handlerOpts)

	// Dashboard
	orgsPath, orgsHandler := orgsv1connect.NewOrgsServiceHandler(
		orgsrpc.NewServer(orgsSvc), handlerOpts)
	projectsPath, projectsHandler := projectsv1connect.NewProjectsServiceHandler(
		projects.NewServer(projectsSvc), handlerOpts)
	appVerificationPath, appVerificationHandler := appverificationv1connect.NewAppVerificationServiceHandler(
		appverificationrpc.NewServer(appverification.NewService(d.pgW)), handlerOpts)
	dashboardsPath, dashboardsHandler := dashboardsv1connect.NewDashboardsServiceHandler(
		dashboardsrpc.NewServer(dashboardsSvc, insightsSvc), handlerOpts)
	// Postgres only: an entitlement is a row, a subscription and the clock, and the
	// allowance it carries enforces nothing, so no ingestion or ClickHouse path is
	// involved.
	entitlementSvc, err := entitlement.NewService(d.pgRo, d.pgW, d.billing)
	if err != nil {
		return fmt.Errorf("entitlement service: %w", err)
	}
	endpointChecker, endpointAnswers, err := newEndpointCheck(ctx, d.jwtKey)
	if err != nil {
		return err
	}
	endpointPath, endpointHandler := endpointv1connect.NewEndpointServiceHandler(endpointAnswers, handlerOpts)
	endpointsSvc := coreendpoints.NewService(d.pgW, d.redis.Unwrap(), projectsSvc, endpointChecker)
	endpointsJob := cron.NewState(d.pgRo, d.pgW, cron.JobEndpoints)
	endpointsPath, endpointsHandler := endpointsv1connect.NewEndpointsServiceHandler(
		endpointsrpc.NewServer(endpointsSvc, entitlementSvc, func(ctx context.Context) (time.Time, error) {
			return endpointsJob.LastRun(ctx, cron.TaskCheckEndpoints)
		}), handlerOpts)
	insightSharesSvc := coreinsightshares.NewService(d.pgW)
	insightSharesPath, insightSharesHandler := insightsharesv1connect.NewInsightSharesServiceHandler(
		insightsharesrpc.NewServer(insightSharesSvc), handlerOpts)
	publicDashboardsPath, publicDashboardsHandler := publicdashboardsv1connect.NewSharedDashboardsServiceHandler(
		publicdashboardsrpc.NewServer(dashboardsSvc, insightSharesSvc, insightsSvc, shareGate), handlerOpts)

	customersPath, customersHandler := customersv1connect.NewCustomersServiceHandler(
		customers.NewServer(corecustomers.NewService(d.pgW)), handlerOpts)
	mcpGrantsPath, mcpGrantsHandler := mcpgrantsv1connect.NewMCPGrantsServiceHandler(
		mcpgrantsrpc.NewServer(mcpOAuth.Grants), handlerOpts)

	// No ClickHouse: the server only reads what `pug cron usage` stored, and
	// MeterWindow is the one method that needs it.
	usagePath, usageHandler := usagev1connect.NewUsageServiceHandler(
		usage.NewServer(coreusage.NewService(d.pgRo, d.pgW)), handlerOpts)

	// The money side, which does talk to the provider, built over the entitlement
	// service.
	subscriptionSvc := subscription.NewService(d.pgRo, d.pgW, d.payments, entitlementSvc)
	// Off the service, like the webhook route, so the name logged here is the one
	// the route mounts at.
	provider := ""
	if v := subscriptionSvc.Verifier(); v != nil {
		provider = v.Name()
	}
	// The likeliest misconfig is a pod missing the flag: every org would then read as
	// having no quota, with nothing failing. Same for a missing provider key.
	slog.InfoContext(ctx, "billing", slog.Bool("enabled", d.billing.Enabled), slog.String("provider", provider),
		slog.Int64("retention_days", d.billing.RetentionDays))
	billingPath, billingHandler := billingv1connect.NewBillingServiceHandler(
		billingrpc.NewServer(subscriptionSvc, meter.NewReader(dbread.New(d.pgW)), endpointsSvc, affiliateProgram), handlerOpts)

	// Session replay for the dashboard. Mounted with or without file storage: without
	// it, the status says so and only the chunk reads fail.
	recordingsElig := eligibility.New(entitlementSvc, time.Now)
	recordingsLimits := corerecordings.NewLimits(d.redis.Unwrap(), d.ch, cookieless.New(d.redis.Unwrap()), time.Now)
	slog.InfoContext(ctx, "session replay", slog.Bool("storage", d.recordings != nil))
	if d.recordings != nil {
		go corerecordings.Watch(ctx, d.recordings, dbread.New(d.pgW), d.nats.GetJetStream(), time.Now)
	}
	recordingsPath, recordingsHandler := recordingsv1connect.NewRecordingsServiceHandler(
		recordingsrpc.NewServer(d.ch, recordingsStore(d.recordings), recordingsElig, recordingsLimits), handlerOpts)

	annotationsSvc := coreannotations.NewService(d.pgW)
	var releasesSvc *corereleases.Service // nil while new versions get no notes: nothing here names one then
	if d.releaseNotes {
		releasesSvc = corereleases.NewService(d.ch, d.pgW)
	}
	findingsSvc := corefindings.NewService(insightsExecutor, annotationsSvc, releasesSvc)
	annotationsPath, annotationsHandler := annotationsv1connect.NewAnnotationsServiceHandler(
		annotationsrpc.NewServer(annotationsSvc, findingsSvc), handlerOpts)
	alertsSvc := corealerts.NewService(d.pgW)
	alertsPath, alertsHandler := alertsv1connect.NewAlertsServiceHandler(
		alertsrpc.NewServer(alertsSvc, d.alertEmails), handlerOpts)
	audiencesPath, audiencesHandler := audiencesv1connect.NewAudiencesServiceHandler(
		audiencesrpc.NewServer(coreaudiences.NewService(d.pgW, d.ch)), handlerOpts)
	goalsSvc := coregoals.NewService(d.pgW, insightsExecutor)
	ideasSvc := coreideas.NewService(d.pgW, insightsExecutor, goalsSvc)
	profilesSvc := coreprofiles.NewService(d.pgW, d.ch).WithLimitedReader(insightsExecutor)
	ideasJob := cron.NewState(d.pgRo, d.pgW, cron.JobIdeas)
	ideasPath, ideasHandler := ideasv1connect.NewIdeasServiceHandler(
		ideasrpc.NewServer(ideasSvc, coreideas.NewJourneys(ideasSvc, profilesSvc), func(ctx context.Context) (time.Time, error) {
			return ideasJob.LastRun(ctx, cron.TaskTestIdeas)
		}), handlerOpts)
	trackingHealthSvc := coretrackinghealth.NewService(d.ch, releasesSvc)
	trackingHealthPath, trackingHealthHandler := trackinghealthv1connect.NewTrackingHealthServiceHandler(
		trackinghealthrpc.NewServer(trackingHealthSvc), handlerOpts)

	// Shared
	sharedProjectsPath, sharedProjectsHandler := sharedprojectsv1connect.NewProjectsServiceHandler(
		sharedprojectsrpc.NewServer(queriesRo, mcpOAuth.Grants), handlerOpts)
	sharedAnnotationsPath, sharedAnnotationsHandler := sharedannotationsv1connect.NewAnnotationsServiceHandler(
		sharedannotationsrpc.NewServer(annotationsSvc), handlerOpts)
	sharedAlertsPath, sharedAlertsHandler := sharedalertsv1connect.NewAlertsServiceHandler(
		sharedalertsrpc.NewServer(alertsSvc, d.alertEmails), handlerOpts)
	goalsPath, goalsHandler := goalsv1connect.NewGoalsServiceHandler(
		goalsrpc.NewServer(goalsSvc), handlerOpts)
	savedEventsPath, savedEventsHandler := savedeventsv1connect.NewSavedEventsServiceHandler(
		savedeventsrpc.NewServer(savedEventsSvc), handlerOpts)
	sharedIdeasPath, sharedIdeasHandler := sharedideasv1connect.NewIdeasServiceHandler(
		sharedideasrpc.NewServer(ideasSvc), handlerOpts)
	sharedTrackingHealthPath, sharedTrackingHealthHandler := sharedtrackinghealthv1connect.NewTrackingHealthServiceHandler(
		sharedtrackinghealthrpc.NewServer(trackingHealthSvc), handlerOpts)
	sharedDashboardsPath, sharedDashboardsHandler := shareddashboardsv1connect.NewDashboardsServiceHandler(
		shareddashboardsrpc.NewServer(dashboardsSvc, d.dashboardURL), handlerOpts)
	insightsPath, insightsHandler := insightsv1connect.NewInsightsServiceHandler(
		insights.NewServer(insightsSvc, insightsExecutor, d.dashboardURL), handlerOpts)
	weeksSvc := weeksummary.NewService(insightsExecutor, findingsSvc, goalsSvc, trackingHealthSvc, annotationsSvc)
	findingsPath, findingsHandler := findingsv1connect.NewFindingsServiceHandler(
		findingsrpc.NewServer(findingsSvc, weeksSvc), handlerOpts)
	activityPath, activityHandler := activityv1connect.NewActivityServiceHandler(
		activityrpc.NewServer(d.ch, insightsSvc, dbread.New(d.pgRo)), handlerOpts)
	sharedProfilesPath, sharedProfilesHandler := profilesv1connect.NewProfilesServiceHandler(
		sharedprofilesrpc.NewServer(profilesSvc, insightsSvc), handlerOpts)

	// SDK
	fromVisitor := connect.WithInterceptors(pogrpc.SDKInterceptors(endpointsSvc)...)
	geoProvider, err := newGeoProvider(ctx)
	if err != nil {
		return err
	}
	uaParser, err := useragent.NewParser()
	if err != nil {
		return err
	}
	crawlerIPs := crawlerips.New(ctx, d.crawlerRanges, crawler.RangeURLs())
	eventsPath, eventsHandler := eventsv1connect.NewEventsServiceHandler(
		eventsrpc.NewServer(d.nats.GetJetStream(), geoProvider, uaParser,
			cookieless.New(d.redis.Unwrap()), crawlerIPs), handlerOpts, fromVisitor)

	mux := http.NewServeMux()

	// No auth, no CORS. Plain paths cannot collide with the RPC routes, which are
	// all /<package>.<Service>/...
	probes := &health{natsClosed: d.nats.IsClosed, rangesLoaded: crawlerIPs.Loaded}
	mux.HandleFunc("/healthz", probes.live)
	mux.HandleFunc("/readyz", probes.ready)

	// AUTHZ CONTRACT: mount every RPC service through handle(), never mux.Handle: it
	// records the service name, and the assertions below fail startup unless the
	// mounted set exactly equals the authz registry.
	mounted := map[string]bool{}
	handle := func(path string, h http.Handler) {
		mounted[strings.Trim(path, "/")] = true
		mux.Handle(path, h)
	}

	// Public (CORS, no auth)
	handle(authPath, pogrpc.WithCORS(ctx, d.corsOrigins, authHandler))
	handle(publicDashboardsPath, pogrpc.WithCORS(ctx, d.corsOrigins, publicDashboardsHandler))
	handle(endpointPath, pogrpc.WithSDKCORS(endpointHandler))

	// Dashboard only (CORS + JWT auth)
	handle(orgsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(orgsHandler)))
	handle(projectsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(projectsHandler)))
	handle(appVerificationPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(appVerificationHandler)))
	handle(dashboardsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(dashboardsHandler)))
	handle(annotationsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(annotationsHandler)))
	handle(alertsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(alertsHandler)))
	handle(audiencesPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(audiencesHandler)))
	handle(ideasPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(ideasHandler)))
	handle(endpointsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(endpointsHandler)))
	handle(insightSharesPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(insightSharesHandler)))
	handle(trackingHealthPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(trackingHealthHandler)))
	handle(customersPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(customersHandler)))
	handle(mcpGrantsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(mcpGrantsHandler)))
	handle(usagePath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(usageHandler)))
	handle(billingPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(billingHandler)))
	handle(recordingsPath, pogrpc.WithCORS(ctx, d.corsOrigins, dashboardMW.Wrap(recordingsHandler)))

	// Shared: Dashboard + private API key (CORS + dual auth)
	handle(sharedProjectsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedProjectsHandler)))
	handle(sharedAnnotationsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedAnnotationsHandler)))
	handle(sharedAlertsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedAlertsHandler)))
	handle(goalsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(goalsHandler)))
	handle(savedEventsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(savedEventsHandler)))
	handle(sharedIdeasPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedIdeasHandler)))
	handle(sharedTrackingHealthPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedTrackingHealthHandler)))
	handle(sharedDashboardsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedDashboardsHandler)))
	handle(insightsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(insightsHandler)))
	handle(findingsPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(findingsHandler)))
	handle(activityPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(activityHandler)))
	handle(sharedProfilesPath, pogrpc.WithCORS(ctx, d.corsOrigins, sharedMW.Wrap(sharedProfilesHandler)))

	// SDK only (API key auth). CORS is wildcard with credentials disabled because
	// customer sites embedding the SDK have arbitrary origins; auth lives entirely
	// in the x-api-key header, so there are no ambient credentials to protect.
	handle(eventsPath, pogrpc.WithSDKCORS(sdkMW.Wrap(eventsHandler)))
	slog.InfoContext(ctx, "profiles", slog.Bool("enabled", bool(d.profiles.Enabled)))
	// What a server isn't set up for stays unmounted, and CheckCompatibility says disabled.
	if d.profiles.Enabled {
		path, handler := sdkprofilesv1connect.NewProfilesSDKServiceHandler(
			sdkprofilesrpc.NewServer(d.nats.GetJetStream()), handlerOpts, fromVisitor)
		handle(path, pogrpc.WithSDKCORS(sdkMW.Wrap(handler)))
	}
	if d.recordings != nil {
		path, handler := sdkrecordingsv1connect.NewRecordingsServiceHandler(
			sdkrecordingsrpc.NewServer(corerecordings.NewChunkPublisher(d.nats.GetJetStream()), recordingsElig, recordingsLimits), handlerOpts, fromVisitor)
		handle(path, pogrpc.WithSDKCORS(sdkMW.Wrap(handler)))
	}

	// CheckCompatibility answers from the version table and from what this server mounts, so it
	// is mounted last. Same CORS as the SDK paths, and no key, so an SDK learns the
	// protocol even when its key has been revoked.
	table := protocolrpc.Table()
	answer, err := protocolrpc.Answer(table, mounted, version.Release)
	if err != nil {
		return err
	}
	protocolPath, protocolHandler := protocolv1connect.NewProtocolServiceHandler(protocolrpc.NewServer(answer), handlerOpts)
	handle(protocolPath, pogrpc.WithSDKCORS(protocolHandler))

	if err := assertServedServicesMatch(mounted, protocolrpc.ConfigurablePackages(table)); err != nil {
		return err
	}
	// The procedure-level half: catches a method added to an already-mounted service,
	// which the service-level check cannot see.
	if err := pogrpc.AssertRegistryMatchesServedProcedures(); err != nil {
		return err
	}

	// Advertises exactly the mounted services, which the checks above tie to the
	// authz registry: a configurable package left unmounted is not advertised.
	reflector := grpcreflect.NewStaticReflector(slices.DeleteFunc(pogrpc.ServedServiceNames(), func(n string) bool { return !mounted[n] })...)
	mux.Handle(grpcreflect.NewHandlerV1(reflector))
	mux.Handle(grpcreflect.NewHandlerV1Alpha(reflector))

	// mcp.Mount owns /mcp: its auth boundary, the OAuth routes when on, and the
	// loopback that replays tool calls through this mux. Mounted directly like
	// reflection: not a Connect service, so the authz-registry contract does not apply.
	if err := mcp.Mount(mux, mux, projectsRepo, mcpOAuth, selfAnalytics); err != nil {
		return fmt.Errorf("mount mcp: %w", err)
	}

	// Mounted directly for the same reason as /mcp. The route is unauthenticated in
	// the middleware sense: it authenticates by HMAC over the raw body.
	if webhook.MountBilling(mux, subscriptionSvc) {
		slog.InfoContext(ctx, "mounted the payments webhook", slog.String("path", webhook.BillingPath(provider)))
	}

	// Always on, since the emails already sent keep their links when alerts are
	// switched off. The token in the link is its only authentication.
	unsubscribe.Mount(mux, alertsSvc, d.dashboardURL)

	// WithCorrelationID wraps the whole mux so auth rejections (which happen outside
	// the interceptor chain) carry an error_id too. ReadTimeout stays unset: it
	// would cap the body as tightly as the headers, and WithRequestLimits already
	// bounds the body's size and time.
	api, err := forProxies(ctx, mux, httpx.NewClient(10*time.Second))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              ":" + d.port,
		Handler:           pogrpc.WithCorrelationID(pogrpc.WithRequestLimits(api)),
		ReadHeaderTimeout: 30 * time.Second,
	}

	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", server.Addr)
	if err != nil {
		slog.ErrorContext(ctx, "failed to listen", slogx.Error(err)) // puglint:exempt (no span at startup)
		return err
	}

	slog.InfoContext(ctx, "Starting server", slog.String("addr", server.Addr))
	if err := serve(ctx, server, ln, func() { probes.draining.Store(true) }, d.drainDelay); err != nil {
		slog.ErrorContext(ctx, "failed to serve", slogx.Error(err)) // puglint:exempt (no span at startup)
		return err
	}

	return nil
}

// serve runs srv until ctx is done, then calls drain and keeps serving for drainDelay
// so the load balancer can stop routing here before the listener closes. In-flight
// requests then get 10s, after which their connections close and their contexts cancel.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, drain func(), drainDelay time.Duration) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	drain()
	slog.InfoContext(ctx, "draining before shutdown", slog.Duration("delay", drainDelay))
	time.Sleep(drainDelay)

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.ErrorContext(shutdownCtx, "server shutdown incomplete, closing remaining connections", slogx.Error(err)) // puglint:exempt (no span at shutdown)
		_ = srv.Close()
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
