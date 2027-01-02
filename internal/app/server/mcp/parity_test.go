package mcp

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
)

// reach is how a connected assistant gets at what one of the app's RPCs does.
type reach struct {
	tool   string // the tool that does it
	later  string // what assistants can't do yet, with that tool or without one
	person string // why it stays with a person
}

func by(tool string) reach           { return reach{tool: tool} }
func partly(tool, debt string) reach { return reach{tool: tool, later: debt} }
func later(debt string) reach        { return reach{later: debt} }
func person(why string) reach        { return reach{person: why} }

const (
	// tileLooks is what only the app reads and sets on a tile. Its target lines aren't the project's goals: whoever gives
	// them to assistants says so on the tools.
	tileLooks = "a tile's comparison, thresholds, target lines, number format, rolling average, running total and shares"

	account  = "it is the person's own account"
	apiKeys  = "a key lets anyone who holds it into the project"
	approval = "what an app may do is for the person to say, not the app"
	members  = "it is about who is in an org and how they sign in"
	money    = "it is about paying"
	storeApp = "it claims a store app for the project"
	watching = "a recording is watched in the app's player"
)

// appRPCs answers for each RPC only the app calls. What a person can do in the app, their assistant should be able to do
// the same day or within days, so a row that says later or partly is a debt.
var appRPCs = map[string]reach{
	"/dashboard.alerts.v1.AlertsService/GetSubscription":    by("list_email_subscriptions"),
	"/dashboard.alerts.v1.AlertsService/UpdateSubscription": by("update_email_subscription"),

	// A session figure, an average or a sum comes from query_insights: explain_change names the note's chart and the windows.
	"/dashboard.annotations.v1.AnnotationsService/Compare": by("explain_change"),
	"/dashboard.annotations.v1.AnnotationsService/Create":  by("create_annotation"),
	"/dashboard.annotations.v1.AnnotationsService/Delete":  by("delete_annotation"),
	"/dashboard.annotations.v1.AnnotationsService/List":    by("list_annotations"),
	"/dashboard.annotations.v1.AnnotationsService/Update":  by("update_annotation"),

	"/dashboard.appverification.v1.AppVerificationService/Create": person(storeApp),
	"/dashboard.appverification.v1.AppVerificationService/Get":    person(storeApp),
	"/dashboard.appverification.v1.AppVerificationService/List":   person(storeApp),
	"/dashboard.appverification.v1.AppVerificationService/Revoke": person(storeApp),

	"/dashboard.audiences.v1.AudiencesService/Create":  later("create an audience"),
	"/dashboard.audiences.v1.AudiencesService/Delete":  later("delete an audience"),
	"/dashboard.audiences.v1.AudiencesService/Get":     later("read an audience"),
	"/dashboard.audiences.v1.AudiencesService/List":    later("list a project's audiences"),
	"/dashboard.audiences.v1.AudiencesService/Preview": later("count who an audience's rules match"),
	"/dashboard.audiences.v1.AudiencesService/Update":  later("change an audience"),

	"/dashboard.billing.v1.BillingService/ConfirmCheckout":       person(money),
	"/dashboard.billing.v1.BillingService/CreateCheckoutSession": person(money),
	"/dashboard.billing.v1.BillingService/CreatePortalSession":   person(money),
	"/dashboard.billing.v1.BillingService/GetBillingStatus":      person(money),
	"/dashboard.billing.v1.BillingService/ListPlans":             person(money),

	"/dashboard.customers.v1.CustomersService/GetMe":       person(account),
	"/dashboard.customers.v1.CustomersService/SetPassword": person(account),

	"/dashboard.dashboards.v1.DashboardsService/AddTiles":       partly("upsert_dashboard", "set "+tileLooks+", or add a tile to a shared dashboard"),
	"/dashboard.dashboards.v1.DashboardsService/Create":         by("upsert_dashboard"),
	"/dashboard.dashboards.v1.DashboardsService/Delete":         later("delete a dashboard"),
	"/dashboard.dashboards.v1.DashboardsService/Get":            partly("get_dashboard", "read "+tileLooks),
	"/dashboard.dashboards.v1.DashboardsService/List":           by("list_dashboards"),
	"/dashboard.dashboards.v1.DashboardsService/QueryDashboard": by("query_insights"),
	"/dashboard.dashboards.v1.DashboardsService/Update":         partly("upsert_dashboard", "turn sharing by link on or off, set the link's password, or edit a shared dashboard"),
	"/dashboard.dashboards.v1.DashboardsService/Upsert":         partly("upsert_dashboard", "set "+tileLooks+", or edit a shared dashboard"),

	"/dashboard.endpoints.v1.EndpointsService/Check":  later("call a proxy on the customer's own site to see whether it works"),
	"/dashboard.endpoints.v1.EndpointsService/Create": later("enter a proxy on the customer's own site"),
	"/dashboard.endpoints.v1.EndpointsService/Delete": later("remove a proxy on the customer's own site"),
	"/dashboard.endpoints.v1.EndpointsService/List":   later("say which proxies a project has, and how they are doing"),

	"/dashboard.ideas.v1.IdeasService/Create":       later("write down an idea"),
	"/dashboard.ideas.v1.IdeasService/Delete":       later("delete an idea"),
	"/dashboard.ideas.v1.IdeasService/Get":          later("read one thing that pug tried by itself, or an idea, with all that its test says"),
	"/dashboard.ideas.v1.IdeasService/List":         partly("list_ideas", "read an idea's months, systems and first sight"),
	"/dashboard.ideas.v1.IdeasService/ListJourneys": later("show a few people who came back or reached a goal, with what they did before"),
	"/dashboard.ideas.v1.IdeasService/ListSearches": later("list what pug tried by itself, with what it found out"),
	"/dashboard.ideas.v1.IdeasService/StartTry":     later("note that the project tries to get more people to do what an idea says"),
	"/dashboard.ideas.v1.IdeasService/StopTry":      later("end a try of an idea"),
	"/dashboard.ideas.v1.IdeasService/Test":         later("test an idea"),
	"/dashboard.ideas.v1.IdeasService/Update":       later("rename an idea"),

	"/dashboard.insightshares.v1.InsightSharesService/Create": later("make a link to one chart"),
	"/dashboard.insightshares.v1.InsightSharesService/Delete": later("delete a link to one chart"),
	"/dashboard.insightshares.v1.InsightSharesService/List":   later("list the links to single charts"),
	"/dashboard.insightshares.v1.InsightSharesService/Update": later("rename a link to one chart, or change its password or whether others may change its dates"),

	"/dashboard.mcpgrants.v1.MCPGrantsService/ApproveAuthorization":  person(approval),
	"/dashboard.mcpgrants.v1.MCPGrantsService/DescribeAuthorization": person(approval),
	"/dashboard.mcpgrants.v1.MCPGrantsService/ListGrants":            person(approval),
	"/dashboard.mcpgrants.v1.MCPGrantsService/RevokeGrant":           person(approval),

	"/dashboard.orgs.v1.OrgsService/AddDomain":           person(members),
	"/dashboard.orgs.v1.OrgsService/Create":              person(members),
	"/dashboard.orgs.v1.OrgsService/DeleteSSOConnection": person(members),
	"/dashboard.orgs.v1.OrgsService/Get":                 person(members),
	"/dashboard.orgs.v1.OrgsService/InviteMember":        person(members),
	"/dashboard.orgs.v1.OrgsService/Leave":               person(members),
	"/dashboard.orgs.v1.OrgsService/List":                person(members),
	"/dashboard.orgs.v1.OrgsService/ListDomains":         person(members),
	"/dashboard.orgs.v1.OrgsService/ListInvitations":     person(members),
	"/dashboard.orgs.v1.OrgsService/ListMembers":         person(members),
	"/dashboard.orgs.v1.OrgsService/ListSSOConnections":  person(members),
	"/dashboard.orgs.v1.OrgsService/RemoveDomain":        person(members),
	"/dashboard.orgs.v1.OrgsService/RemoveMember":        person(members),
	"/dashboard.orgs.v1.OrgsService/ResendInvite":        person(members),
	"/dashboard.orgs.v1.OrgsService/RevokeInvite":        person(members),
	"/dashboard.orgs.v1.OrgsService/SetDomainSettings":   person(members),
	"/dashboard.orgs.v1.OrgsService/SetSSOConnection":    person(members),
	"/dashboard.orgs.v1.OrgsService/UpdateDisplayName":   person(members),
	"/dashboard.orgs.v1.OrgsService/UpdateDomain":        person(members),
	"/dashboard.orgs.v1.OrgsService/UpdateMemberRole":    person(members),
	"/dashboard.orgs.v1.OrgsService/VerifyDomain":        person(members),

	"/dashboard.projects.v1.ProjectsService/BatchGet":             partly("list_projects", "read a project's theme and recording settings"),
	"/dashboard.projects.v1.ProjectsService/Create":               later("create a project"),
	"/dashboard.projects.v1.ProjectsService/CreateApiKey":         person(apiKeys),
	"/dashboard.projects.v1.ProjectsService/Delete":               person("it erases the project's data"),
	"/dashboard.projects.v1.ProjectsService/DeleteApiKey":         person(apiKeys),
	"/dashboard.projects.v1.ProjectsService/Get":                  partly("list_projects", "read a project's theme and recording settings"),
	"/dashboard.projects.v1.ProjectsService/ListApiKeys":          person(apiKeys),
	"/dashboard.projects.v1.ProjectsService/UpdateFCMServiceJSON": person("it stores a private key"),
	"/dashboard.projects.v1.ProjectsService/UpdateMeta":           later("rename a project, or change its time zone, theme or recording settings"),

	"/dashboard.recordings.v1.RecordingsService/EstimateRecordings":  later("estimate how many of a project's sessions it could record"),
	"/dashboard.recordings.v1.RecordingsService/GetRecording":        person(watching),
	"/dashboard.recordings.v1.RecordingsService/GetRecordingStatus":  later("say whether a project can record sessions, and how many it recorded this period"),
	"/dashboard.recordings.v1.RecordingsService/ListRecordingChunks": person(watching),
	"/dashboard.recordings.v1.RecordingsService/ListRecordings":      later("list a project's recorded sessions"),

	"/dashboard.trackinghealth.v1.TrackingHealthService/GetTrackingHealth": by("check_tracking_health"),

	"/dashboard.usage.v1.UsageService/GetUsage": later("say how many events an org has used this billing period"),
}

// It fails when the app can do something that assistants can't and nobody decided so.
func TestAppRPCsReachAssistants(t *testing.T) {
	exposed := map[string]bool{}
	for _, d := range toolPolicy {
		if d.exposed() {
			exposed[d.curated] = true
		}
	}
	served := map[string]bool{}
	for _, service := range pogrpc.ServedServiceNames() {
		if !strings.HasPrefix(service, "dashboard.") {
			continue
		}
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
		if err != nil {
			t.Fatalf("find %s: %v", service, err)
		}
		methods := d.(protoreflect.ServiceDescriptor).Methods()
		for i := range methods.Len() {
			procedure := "/" + service + "/" + string(methods.Get(i).Name())
			served[procedure] = true
			if appRPCs[procedure] == (reach{}) {
				t.Errorf("%s has no row: name the tool that does the same, or say why assistants don't get it", procedure)
			}
		}
	}
	for procedure, r := range appRPCs {
		if !served[procedure] {
			t.Errorf("%s has a row, but the app has no such RPC", procedure)
		}
		if r.tool != "" && !exposed[r.tool] {
			t.Errorf("%s names %q, which isn't a tool assistants get", procedure, r.tool)
		}
	}
}
