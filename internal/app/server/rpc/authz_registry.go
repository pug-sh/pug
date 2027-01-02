package rpc

import (
	"sort"
	"strings"

	"github.com/pug-sh/pug/internal/app/server/rpc/authzspec"
	"github.com/pug-sh/pug/internal/core/authz"
)

// permissionRegistry maps every served RPC procedure to its authz decision. The
// authzspec constructors are what make "role-gated if and only if
// resource+action+orgSource" hold by construction (see that package's doc); the
// optional trailing string is a note for the reader.
//
// OrgGated resolves the caller's org from the request message's GetOrgId (org
// control plane); ProjGated resolves it from the x-project-id project
// (principal.Project.OrgID: project data plane + project-lifecycle writes).
//
// TestPermissionRegistryCoversAllProcedures asserts this map is exactly the set
// of served procedures, derived from the generated handler interfaces by
// reflection: no RPC ships without a decision, and no entry outlives its RPC.
var permissionRegistry = map[string]authzspec.Spec{
	// --- public.auth.v1.AuthService ---
	"/public.auth.v1.AuthService/SignInWithEmail":    authzspec.Public(),
	"/public.auth.v1.AuthService/RequestMagicLink":   authzspec.Public(),
	"/public.auth.v1.AuthService/DescribeMagicLink":  authzspec.Public("authorized by possession of the link's token, like CompleteMagicLink"),
	"/public.auth.v1.AuthService/CompleteMagicLink":  authzspec.Public("invite acceptance is authorized by invite-token possession, not an org role"),
	"/public.auth.v1.AuthService/CompleteOIDCSignIn": authzspec.Public(),
	"/public.auth.v1.AuthService/GetAuthConfig":      authzspec.Public(),
	"/public.auth.v1.AuthService/RefreshSession":     authzspec.Public("runs after access-token expiry; authorized by refresh-token possession"),
	"/public.auth.v1.AuthService/SignOut":            authzspec.Public(),
	"/public.auth.v1.AuthService/DiscoverSignIn":     authzspec.Public("reveals only facts about a domain, never whether an account exists"),
	"/public.auth.v1.AuthService/DemoSignIn":         authzspec.Public("credential-less demo viewer login; gated by PUG_DEMO_ENABLED, and the minted principal is a read-only org viewer"),

	// --- public.dashboards.v1.SharedDashboardsService ---
	"/public.dashboards.v1.SharedDashboardsService/Query":  authzspec.Public("authorized by share_id, and by viewer_token if the link has a password"),
	"/public.dashboards.v1.SharedDashboardsService/Unlock": authzspec.Public("authorized by share_id and the link's password"),

	// --- public.protocol.v1.ProtocolService ---
	"/public.protocol.v1.ProtocolService/CheckCompatibility": authzspec.Public("the same answer for every caller"),

	// --- public.endpoint.v1.EndpointService ---
	"/public.endpoint.v1.EndpointService/Check": authzspec.Public("says only what arrived with the caller's own call, so that a proxy can be tried before anything is set up"),

	// --- dashboard.orgs.v1.OrgsService ---
	"/dashboard.orgs.v1.OrgsService/List":                authzspec.SelfRead("returns only the caller's orgs"),
	"/dashboard.orgs.v1.OrgsService/Create":              authzspec.SelfWrite("any authenticated customer may create an org, unless their email's domain restricts it (enforced in core)"),
	"/dashboard.orgs.v1.OrgsService/Leave":               authzspec.SelfWrite("self-service; last-admin/last-member guards live in the service"),
	"/dashboard.orgs.v1.OrgsService/Get":                 authzspec.OrgGated(authz.ResourceOrg, authz.ActionRead, "non-members are denied identically whether or not the org exists, so existence stays hidden"),
	"/dashboard.orgs.v1.OrgsService/ListMembers":         authzspec.OrgGated(authz.ResourceMember, authz.ActionRead),
	"/dashboard.orgs.v1.OrgsService/UpdateDisplayName":   authzspec.OrgGated(authz.ResourceOrg, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/InviteMember":        authzspec.OrgGated(authz.ResourceInvitation, authz.ActionCreate),
	"/dashboard.orgs.v1.OrgsService/ResendInvite":        authzspec.OrgGated(authz.ResourceInvitation, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/RevokeInvite":        authzspec.OrgGated(authz.ResourceInvitation, authz.ActionDelete),
	"/dashboard.orgs.v1.OrgsService/ListInvitations":     authzspec.OrgGated(authz.ResourceInvitation, authz.ActionRead),
	"/dashboard.orgs.v1.OrgsService/RemoveMember":        authzspec.OrgGated(authz.ResourceMember, authz.ActionDelete),
	"/dashboard.orgs.v1.OrgsService/UpdateMemberRole":    authzspec.OrgGated(authz.ResourceMember, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/ListDomains":         authzspec.OrgGated(authz.ResourceDomain, authz.ActionRead, "admin-only: a pending domain's TXT value is a live claim token"),
	"/dashboard.orgs.v1.OrgsService/SetDomainSettings":   authzspec.OrgGated(authz.ResourceDomain, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/AddDomain":           authzspec.OrgGated(authz.ResourceDomain, authz.ActionCreate),
	"/dashboard.orgs.v1.OrgsService/VerifyDomain":        authzspec.OrgGated(authz.ResourceDomain, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/RemoveDomain":        authzspec.OrgGated(authz.ResourceDomain, authz.ActionDelete),
	"/dashboard.orgs.v1.OrgsService/UpdateDomain":        authzspec.OrgGated(authz.ResourceDomain, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/ListSSOConnections":  authzspec.OrgGated(authz.ResourceDomain, authz.ActionRead),
	"/dashboard.orgs.v1.OrgsService/SetSSOConnection":    authzspec.OrgGated(authz.ResourceDomain, authz.ActionUpdate),
	"/dashboard.orgs.v1.OrgsService/DeleteSSOConnection": authzspec.OrgGated(authz.ResourceDomain, authz.ActionDelete),

	// --- dashboard.projects.v1.ProjectsService ---
	"/dashboard.projects.v1.ProjectsService/BatchGet":             authzspec.OrgGated(authz.ResourceProject, authz.ActionRead),
	"/dashboard.projects.v1.ProjectsService/Create":               authzspec.OrgGated(authz.ResourceProject, authz.ActionCreate, "interceptor is the coarse gate; the authoritative admin check is race-safe in the CreateProjectAsAdmin CTE"),
	"/dashboard.projects.v1.ProjectsService/Get":                  authzspec.Project(),
	"/dashboard.projects.v1.ProjectsService/Delete":               authzspec.ProjGated(authz.ResourceProject, authz.ActionDelete, "admin-only; org resolved from the x-project-id project"),
	"/dashboard.projects.v1.ProjectsService/UpdateMeta":           authzspec.ProjGated(authz.ResourceProject, authz.ActionUpdate, "admin-only; org resolved from the x-project-id project"),
	"/dashboard.projects.v1.ProjectsService/UpdateFCMServiceJSON": authzspec.ProjGated(authz.ResourceProject, authz.ActionUpdate, "admin-only; org resolved from the x-project-id project"),
	"/dashboard.projects.v1.ProjectsService/ListApiKeys":          authzspec.ProjGated(authz.ResourceAPIKey, authz.ActionRead, "every role; a private key is only ever returned masked"),
	"/dashboard.projects.v1.ProjectsService/CreateApiKey":         authzspec.ProjGated(authz.ResourceAPIKey, authz.ActionCreate, "admin-only; org resolved from the x-project-id project"),
	"/dashboard.projects.v1.ProjectsService/DeleteApiKey":         authzspec.ProjGated(authz.ResourceAPIKey, authz.ActionDelete, "admin-only; org resolved from the x-project-id project"),

	// --- dashboard.appverification.v1.AppVerificationService ---
	"/dashboard.appverification.v1.AppVerificationService/Create": authzspec.JWTProjGated(authz.ResourceAppClaim, authz.ActionCreate),
	"/dashboard.appverification.v1.AppVerificationService/Get":    authzspec.JWTProjGated(authz.ResourceAppClaim, authz.ActionRead),
	"/dashboard.appverification.v1.AppVerificationService/List":   authzspec.JWTProjGated(authz.ResourceAppClaim, authz.ActionRead),
	"/dashboard.appverification.v1.AppVerificationService/Revoke": authzspec.JWTProjGated(authz.ResourceAppClaim, authz.ActionDelete),

	// --- dashboard.annotations.v1.AnnotationsService ---
	"/dashboard.annotations.v1.AnnotationsService/List":    authzspec.ProjGated(authz.ResourceAnnotation, authz.ActionRead),
	"/dashboard.annotations.v1.AnnotationsService/Create":  authzspec.ProjGated(authz.ResourceAnnotation, authz.ActionCreate),
	"/dashboard.annotations.v1.AnnotationsService/Update":  authzspec.ProjGated(authz.ResourceAnnotation, authz.ActionUpdate),
	"/dashboard.annotations.v1.AnnotationsService/Delete":  authzspec.ProjGated(authz.ResourceAnnotation, authz.ActionDelete),
	"/dashboard.annotations.v1.AnnotationsService/Compare": authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead, "counts what the caller could count with Query"),

	// --- dashboard.alerts.v1.AlertsService ---
	"/dashboard.alerts.v1.AlertsService/GetSubscription":    authzspec.SelfRead("the caller's own choice, on a project they can read"),
	"/dashboard.alerts.v1.AlertsService/UpdateSubscription": authzspec.SelfWrite("changes only whether the caller is emailed, so viewers may too"),

	// --- dashboard.ideas.v1.IdeasService ---
	"/dashboard.ideas.v1.IdeasService/List":         authzspec.ProjGated(authz.ResourceIdea, authz.ActionRead),
	"/dashboard.ideas.v1.IdeasService/ListSearches": authzspec.ProjGated(authz.ResourceIdea, authz.ActionRead),
	"/dashboard.ideas.v1.IdeasService/Get":          authzspec.ProjGated(authz.ResourceIdea, authz.ActionRead),
	"/dashboard.ideas.v1.IdeasService/Create":       authzspec.ProjGated(authz.ResourceIdea, authz.ActionCreate),
	"/dashboard.ideas.v1.IdeasService/Update":       authzspec.ProjGated(authz.ResourceIdea, authz.ActionUpdate),
	"/dashboard.ideas.v1.IdeasService/Delete":       authzspec.ProjGated(authz.ResourceIdea, authz.ActionDelete),
	"/dashboard.ideas.v1.IdeasService/Test":         authzspec.ProjGated(authz.ResourceIdea, authz.ActionUpdate, "it stores what it finds, and reads up to a year"),
	"/dashboard.ideas.v1.IdeasService/StartTry":     authzspec.ProjGated(authz.ResourceIdea, authz.ActionUpdate, "it can take up what pug found, and reads the last 90 days"),
	"/dashboard.ideas.v1.IdeasService/StopTry":      authzspec.ProjGated(authz.ResourceIdea, authz.ActionUpdate),
	"/dashboard.ideas.v1.IdeasService/ListJourneys": authzspec.ProjGatedByBoth(authz.ResourceIdea, authz.ActionRead,
		authz.ResourceProfile, authz.ActionRead, "it names people"),

	// --- dashboard.endpoints.v1.EndpointsService ---
	"/dashboard.endpoints.v1.EndpointsService/List":   authzspec.ProjGated(authz.ResourceEndpoint, authz.ActionRead),
	"/dashboard.endpoints.v1.EndpointsService/Create": authzspec.ProjGated(authz.ResourceEndpoint, authz.ActionCreate, "admin-only: pug then believes what the proxy says about visitors"),
	"/dashboard.endpoints.v1.EndpointsService/Delete": authzspec.ProjGated(authz.ResourceEndpoint, authz.ActionDelete, "admin-only"),
	"/dashboard.endpoints.v1.EndpointsService/Check":  authzspec.ProjGated(authz.ResourceEndpoint, authz.ActionUpdate, "admin-only: it calls the customer's site and stores what it finds"),

	// --- dashboard.insightshares.v1.InsightSharesService ---
	"/dashboard.insightshares.v1.InsightSharesService/List":   authzspec.ProjGated(authz.ResourceInsightShare, authz.ActionRead),
	"/dashboard.insightshares.v1.InsightSharesService/Create": authzspec.ProjGated(authz.ResourceInsightShare, authz.ActionCreate),
	"/dashboard.insightshares.v1.InsightSharesService/Update": authzspec.ProjGated(authz.ResourceInsightShare, authz.ActionUpdate),
	"/dashboard.insightshares.v1.InsightSharesService/Delete": authzspec.ProjGated(authz.ResourceInsightShare, authz.ActionDelete),

	// --- dashboard.trackinghealth.v1.TrackingHealthService ---
	"/dashboard.trackinghealth.v1.TrackingHealthService/GetTrackingHealth": authzspec.ProjGated(authz.ResourceTrackingHealth, authz.ActionRead),

	// --- dashboard.audiences.v1.AudiencesService ---
	"/dashboard.audiences.v1.AudiencesService/Create":  authzspec.ProjGated(authz.ResourceAudience, authz.ActionCreate),
	"/dashboard.audiences.v1.AudiencesService/Get":     authzspec.ProjGated(authz.ResourceAudience, authz.ActionRead),
	"/dashboard.audiences.v1.AudiencesService/List":    authzspec.ProjGated(authz.ResourceAudience, authz.ActionRead),
	"/dashboard.audiences.v1.AudiencesService/Update":  authzspec.ProjGated(authz.ResourceAudience, authz.ActionUpdate),
	"/dashboard.audiences.v1.AudiencesService/Delete":  authzspec.ProjGated(authz.ResourceAudience, authz.ActionDelete),
	"/dashboard.audiences.v1.AudiencesService/Preview": authzspec.ProjGated(authz.ResourceAudience, authz.ActionRead),

	// --- dashboard.dashboards.v1.DashboardsService ---
	"/dashboard.dashboards.v1.DashboardsService/Get":            authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
	"/dashboard.dashboards.v1.DashboardsService/List":           authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
	"/dashboard.dashboards.v1.DashboardsService/QueryDashboard": authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
	"/dashboard.dashboards.v1.DashboardsService/Create":         authzspec.ProjGated(authz.ResourceDashboard, authz.ActionCreate),
	"/dashboard.dashboards.v1.DashboardsService/Update":         authzspec.ProjGated(authz.ResourceDashboard, authz.ActionUpdate),
	"/dashboard.dashboards.v1.DashboardsService/Delete":         authzspec.ProjGated(authz.ResourceDashboard, authz.ActionDelete),
	"/dashboard.dashboards.v1.DashboardsService/AddTiles":       authzspec.ProjGated(authz.ResourceDashboard, authz.ActionUpdate, "appends tiles to an existing dashboard"),
	"/dashboard.dashboards.v1.DashboardsService/Upsert":         authzspec.ProjGated(authz.ResourceDashboard, authz.ActionUpdate, "reconciles tiles of an existing dashboard"),

	// --- dashboard.usage.v1.UsageService ---
	"/dashboard.usage.v1.UsageService/GetUsage": authzspec.OrgGated(authz.ResourceUsage, authz.ActionRead),

	// --- dashboard.billing.v1.BillingService ---
	"/dashboard.billing.v1.BillingService/GetBillingStatus":      authzspec.OrgGated(authz.ResourceBilling, authz.ActionRead),
	"/dashboard.billing.v1.BillingService/ListPlans":             authzspec.OrgGated(authz.ResourceBilling, authz.ActionRead, "on the viewer floor: whoever reads the allowance banner is who wants to see what is on sale"),
	"/dashboard.billing.v1.BillingService/CreateCheckoutSession": authzspec.OrgGated(authz.ResourceBilling, authz.ActionCreate, "admin-only; starting a checkout spends money"),
	"/dashboard.billing.v1.BillingService/CreatePortalSession":   authzspec.OrgGated(authz.ResourceBilling, authz.ActionCreate, "admin-only; the portal reaches invoices"),
	"/dashboard.billing.v1.BillingService/ConfirmCheckout":       authzspec.OrgGated(authz.ResourceBilling, authz.ActionCreate, "admin-only; the other half of starting, and it writes the subscription row"),

	// --- dashboard.recordings.v1.RecordingsService: session replay reads, as event data ---
	"/dashboard.recordings.v1.RecordingsService/GetRecordingStatus":  authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/dashboard.recordings.v1.RecordingsService/ListRecordings":      authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/dashboard.recordings.v1.RecordingsService/GetRecording":        authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/dashboard.recordings.v1.RecordingsService/ListRecordingChunks": authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/dashboard.recordings.v1.RecordingsService/EstimateRecordings":  authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),

	// --- dashboard.customers.v1.CustomersService ---
	"/dashboard.customers.v1.CustomersService/GetMe":       authzspec.SelfRead(),
	"/dashboard.customers.v1.CustomersService/SetPassword": authzspec.SelfWrite(),

	// --- dashboard.mcpgrants.v1.MCPGrantsService ---
	"/dashboard.mcpgrants.v1.MCPGrantsService/DescribeAuthorization": authzspec.SelfRead("lists only the caller's own projects"),
	"/dashboard.mcpgrants.v1.MCPGrantsService/ApproveAuthorization":  authzspec.SelfWrite("the grant acts with the caller's own role, only in orgs they joined before approving"),
	"/dashboard.mcpgrants.v1.MCPGrantsService/ListGrants":            authzspec.SelfRead("returns only the caller's grants"),
	"/dashboard.mcpgrants.v1.MCPGrantsService/RevokeGrant":           authzspec.SelfWrite("revokes only the caller's own grant"),

	// --- shared.projects.v1.ProjectsService ---
	"/shared.projects.v1.ProjectsService/List": authzspec.SelfRead("lists only what the credential reads: a key its own project, a session its person's orgs, a grant the orgs it reads"),

	// --- shared.annotations.v1.AnnotationsService ---
	"/shared.annotations.v1.AnnotationsService/List":   authzspec.ProjGated(authz.ResourceAnnotation, authz.ActionRead),
	"/shared.annotations.v1.AnnotationsService/Create": authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate, "a note shows who wrote it, and a private key is nobody"),
	"/shared.annotations.v1.AnnotationsService/Update": authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionUpdate, "a note shows who wrote it, and a private key is nobody"),
	"/shared.annotations.v1.AnnotationsService/Delete": authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionDelete, "a note shows who wrote it, and a private key is nobody"),

	// --- shared.alerts.v1.AlertsService ---
	"/shared.alerts.v1.AlertsService/ListSubscriptions":  authzspec.SelfRead("the caller's own choices, on a project they can read; the handler refuses a private key, which is nobody"),
	"/shared.alerts.v1.AlertsService/UpdateSubscription": authzspec.SelfWrite("changes only whether the caller is emailed, so viewers may too; the handler refuses a private key, which is nobody"),

	// --- shared.goals.v1.GoalsService ---
	"/shared.goals.v1.GoalsService/List":    authzspec.ProjGated(authz.ResourceGoal, authz.ActionRead),
	"/shared.goals.v1.GoalsService/Suggest": authzspec.ProjGated(authz.ResourceGoal, authz.ActionRead),
	"/shared.goals.v1.GoalsService/Preview": authzspec.ProjGated(authz.ResourceGoal, authz.ActionRead),
	"/shared.goals.v1.GoalsService/Create":  authzspec.ProjGated(authz.ResourceGoal, authz.ActionCreate),
	"/shared.goals.v1.GoalsService/Update":  authzspec.ProjGated(authz.ResourceGoal, authz.ActionUpdate),
	"/shared.goals.v1.GoalsService/Delete":  authzspec.ProjGated(authz.ResourceGoal, authz.ActionDelete),

	// --- shared.savedevents.v1.SavedEventsService ---
	"/shared.savedevents.v1.SavedEventsService/List":    authzspec.ProjGated(authz.ResourceSavedEvent, authz.ActionRead),
	"/shared.savedevents.v1.SavedEventsService/Preview": authzspec.ProjGated(authz.ResourceSavedEvent, authz.ActionRead),
	"/shared.savedevents.v1.SavedEventsService/Create":  authzspec.ProjGated(authz.ResourceSavedEvent, authz.ActionCreate),
	"/shared.savedevents.v1.SavedEventsService/Update":  authzspec.ProjGated(authz.ResourceSavedEvent, authz.ActionUpdate),
	"/shared.savedevents.v1.SavedEventsService/Delete":  authzspec.ProjGated(authz.ResourceSavedEvent, authz.ActionDelete),

	// --- shared.ideas.v1.IdeasService ---
	"/shared.ideas.v1.IdeasService/List": authzspec.ProjGated(authz.ResourceIdea, authz.ActionRead),

	// --- shared.trackinghealth.v1.TrackingHealthService ---
	"/shared.trackinghealth.v1.TrackingHealthService/GetTrackingHealth": authzspec.ProjGated(authz.ResourceTrackingHealth, authz.ActionRead),

	// --- shared.dashboards.v1.DashboardsService ---
	"/shared.dashboards.v1.DashboardsService/List":   authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
	"/shared.dashboards.v1.DashboardsService/Get":    authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
	"/shared.dashboards.v1.DashboardsService/Upsert": authzspec.ProjGated(authz.ResourceDashboard, authz.ActionUpdate, "creates or edits a dashboard; creating and updating need the same roles"),

	// --- shared.insights.v1.InsightsService ---
	"/shared.insights.v1.InsightsService/Query":             authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),
	"/shared.insights.v1.InsightsService/SegmentUsers":      authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),
	"/shared.insights.v1.InsightsService/GetFilterSchema":   authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),
	"/shared.insights.v1.InsightsService/GetGuide":          authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),
	"/shared.insights.v1.InsightsService/GetPropertyValues": authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),

	// --- shared.findings.v1.FindingsService ---
	"/shared.findings.v1.FindingsService/Explain":       authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead, "counts what the caller could count with Query"),
	"/shared.findings.v1.FindingsService/SummarizeWeek": authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead, "counts what the caller could count with Query, and reads notes and goals, which every role reads"),

	// --- shared.activity.v1.ActivityService ---
	"/shared.activity.v1.ActivityService/GetActivityFeed":    authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetEventExplorer":   authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetFilterSchema":    authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetPropertyValues":  authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetActivityHeatmap": authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetProfileSessions": authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),
	"/shared.activity.v1.ActivityService/GetProfileStats":    authzspec.ProjGated(authz.ResourceActivity, authz.ActionRead),

	// --- shared.profiles.v1.ProfilesService ---
	"/shared.profiles.v1.ProfilesService/Get":                authzspec.ProjGated(authz.ResourceProfile, authz.ActionRead),
	"/shared.profiles.v1.ProfilesService/GetByExternalId":    authzspec.ProjGated(authz.ResourceProfile, authz.ActionRead),
	"/shared.profiles.v1.ProfilesService/List":               authzspec.ProjGated(authz.ResourceProfile, authz.ActionRead),
	"/shared.profiles.v1.ProfilesService/GetDeletionRequest": authzspec.ProjGated(authz.ResourceProfile, authz.ActionRead),
	"/shared.profiles.v1.ProfilesService/Delete":             authzspec.ProjGated(authz.ResourceProfile, authz.ActionDelete),
	"/shared.profiles.v1.ProfilesService/DeleteDataSubject":  authzspec.ProjGated(authz.ResourceProfile, authz.ActionDelete, "GDPR/DPDP erasure; member+ on the JWT path, coarse on private key"),

	// --- sdk.profiles.v1.ProfilesSDKService ---
	"/sdk.profiles.v1.ProfilesSDKService/Identify":      authzspec.SDKKey(),
	"/sdk.profiles.v1.ProfilesSDKService/BatchIdentify": authzspec.SDKKey(),

	// --- sdk.events.v1.EventsService ---
	"/sdk.events.v1.EventsService/BatchCreate": authzspec.SDKKey(),

	// --- sdk.recordings.v1.RecordingsService: mounted only with file storage ---
	"/sdk.recordings.v1.RecordingsService/GetRecordingSettings": authzspec.SDKKey(),
	"/sdk.recordings.v1.RecordingsService/UploadRecordingChunk": authzspec.SDKKey(),
}

// ServedServiceNames returns the distinct service names in the registry, sorted.
// Because TestPermissionRegistryCoversAllProcedures pins the registry to exactly
// the served procedures, this is the authoritative "what is served" list:
// server.start uses it both to advertise gRPC reflection and to assert (via
// assertServedServicesMatch) that every mounted service has an authz decision.
func ServedServiceNames() []string {
	seen := map[string]struct{}{}
	var names []string
	for proc := range permissionRegistry {
		trimmed := strings.TrimPrefix(proc, "/")
		slash := strings.LastIndexByte(trimmed, '/')
		if slash <= 0 {
			continue
		}
		svc := trimmed[:slash]
		if _, ok := seen[svc]; !ok {
			seen[svc] = struct{}{}
			names = append(names, svc)
		}
	}
	sort.Strings(names)
	return names
}
