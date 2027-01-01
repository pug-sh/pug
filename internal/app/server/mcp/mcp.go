// Package mcp mounts pug's shared analytics API as a Model Context Protocol
// (MCP) endpoint at /mcp. It is a thin adapter: every MCP tool call is
// forwarded back through the server's own Connect stack in-process (see
// loopbackClient), so validation, authentication and authorization run as for an
// external API request, except that only the loopback admits an MCP access token.
// No business logic, auth or validation is duplicated here. With OAuth on, it also
// serves the token endpoint and the metadata clients discover it from (oauth.go).
//
// Tools are generated from the shared protos by protoc-gen-go-mcp (the *v1mcp
// packages); this package selects the ones to expose, gives each a curated
// name and title, and serves them over the official modelcontextprotocol/go-sdk
// streamable HTTP transport in stateless mode.
package mcp

import (
	"net/http"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	activityv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1/sharedalertsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1/sharedalertsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1/shareddashboardsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1/shareddashboardsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
	findingsv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1/goalsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1/goalsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1/sharedideasv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1/sharedideasv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1connect"
	insightsv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	profilesv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/projects/v1/sharedprojectsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/projects/v1/sharedprojectsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1/savedeventsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1/savedeventsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1mcp"
	mcpruntime "github.com/redpanda-data/protoc-gen-go-mcp/pkg/runtime"
)

const (
	serverName    = "pug"
	serverVersion = "0.1.0"

	// loopbackBaseURL is a placeholder base URL for the in-process Connect
	// clients. The loopback routes by URL path through the server mux and ignores
	// the host, so the value only has to be a syntactically valid absolute URL.
	loopbackBaseURL = "http://mcp.loopback"
)

// instructions is the MCP server's guidance to agents, returned during
// initialization. It points them at the schema-discovery tools before querying,
// and, critically, separates the project-wide tools from the per-profile ones,
// because reaching for a per-profile tool to answer a project-wide question is the
// most likely way for an agent to go wrong here.
//
// Every exposed tool must be named here and no hidden one may be:
// TestInstructionsMatchToolPolicy pins this against toolPolicy, since prose has no
// compile-time link to the tool table.
const instructions = `pug is a product-analytics platform. Every tool reads, except upsert_dashboard, update_email_subscription, and the ones that create, update and delete chart notes, goals and saved events.

Every tool but list_projects works in one project, named by its project_id argument. Call list_projects first, and when more than one could fit, ask which.

Start by discovering what data exists:
- get_insights_filter_schema (or get_activity_filter_schema) lists the event kinds and the property keys/types to filter and break down by.
- get_insights_property_values (or get_activity_property_values) lists a property's observed values.
- list_saved_events has the team's names for events that mean the same, such as "Signed up", to query as one.

Project-wide questions ("how many", "what is trending", "where do users drop off"):
- query_insights is the main analysis tool, with a type of insight for each kind of question. Read get_insights_guide before your first query of a type.
- When someone asks about a week, call summarize_week first.
- When someone asks why a number moved, find the cause. Call explain_change on the chart's query and the span that moved, and read the notes around that time with list_annotations. Then follow what moved with the other tools: the pages and campaigns behind a source, the events around the moment it started, the same span in related numbers. Answer with the most likely cause, what points to it, what doesn't fit, and how sure you are. If observed.usual is true, say first that the count is within its usual range.
- When someone asks what a release or a campaign changed, call explain_change with the annotation_id of its note. For a session figure, an average or a sum, ask query_insights about the windows it answers with.
- When someone asks what brings people back or leads to a goal, call list_ideas first: it says which of the team's guesses hold up.
- explore_events browses the raw event stream across all users.
- check_tracking_health says what is wrong with a project's events, like one that stopped.

Individual users:
- get_profile looks up one user by any of their ids, and get_profile_by_external_id only by the one your application assigned.
- get_activity_feed, get_activity_heatmap, get_profile_sessions and get_profile_stats each describe a SINGLE user, by the distinct_id that a profile lookup gives you. For project-wide questions, use query_insights.
- get_deletion_request reports the status of a data-erasure request.

Dashboards:
- list_dashboards lists the project's dashboards, and get_dashboard returns one with its tiles.
- upsert_dashboard creates a dashboard, or edits one given its id and the update_time from get_dashboard or your last upsert_dashboard. Get each insight tile right with query_insights first. Tiles you leave out stay as they are. Remove a tile only when the person asks.

Chart notes:
- list_annotations returns the notes that people and pug put on the project's charts in a window.
- create_annotation adds one in the person's name. When to add one, and what it says, is up to the person: if they haven't said, offer it first.
- update_annotation changes a note, such as ending one that was ongoing. delete_annotation removes one for everyone. Touch a note you didn't add only when the person asks.

Goals and saved events (for the whole project, so change them only when the person asks or agrees):
- list_goals returns what the team wants visitors to do, which pug's notes about a surge count.
- When there are none, offer to set some: suggest_goals says what visitors do that could be one, and preview_goal counts anything else. create_goal, update_goal and delete_goal change them.
- preview_saved_event, create_saved_event, update_saved_event and delete_saved_event do the same for saved events.

Emails:
- list_email_subscriptions says which emails about a project the person gets from pug. When they want to hear without asking that visitors stopped, that a source sends far more, or how their week went, offer the one that fits, and turn it on with update_email_subscription only when they agree.`

// newHandler builds the /mcp streamable-HTTP handler. loopback is the server mux
// that each tool call is replayed through in-process. It is unexported so Mount
// stays the only way to obtain a /mcp handler: the handler is useless (and
// unauthenticated) without the middleware sandwich Mount wraps around it.
//
// It returns an error if the generated tool set has drifted from the curated
// policy table (a tool with no disposition, or a stale entry), so a codegen change
// that adds or renames a shared RPC fails server startup rather than silently
// shipping an unnamed or missing tool.
//
// Stateless is load-bearing, not a tuning knob: it makes the go-sdk build a fresh
// session per HTTP request and thread that request's context into the tool
// handler, which is how loopbackClient resolves the caller's own credential. In
// stateful mode the session context is captured once at initialize and reused for
// every later call on that session, which would turn per-request credential
// scoping into a stale-credential bug.
func newHandler(loopback http.Handler, sender eventSender) (http.Handler, error) {
	raw := gomcp.NewServer(
		&gomcp.Implementation{Name: serverName, Version: serverVersion},
		&gomcp.ServerOptions{Instructions: instructions},
	)
	if err := registerRenamed(raw, func(srv mcpruntime.MCPServer) {
		registerTools(srv, loopback)
	}); err != nil {
		return nil, err
	}
	raw.AddReceivingMiddleware(reportUse(sender))

	return gomcp.NewStreamableHTTPHandler(
		func(*http.Request) *gomcp.Server { return raw },
		&gomcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	), nil
}

// projectArg is the argument every tool but list_projects takes. The loopback sends
// it on as x-project-id, where auth checks the credential reads that project.
// Required though a key names its own project: a token call without it fails.
var projectArg = mcpruntime.ExtraProperty{
	Name:        "project_id",
	Description: "The id of the project, from list_projects.",
	Required:    true,
	ContextKey:  projectIDKey{},
}

// registerTools forwards each exposed shared RPC to the MCP server through an
// in-process loopback Connect client. srv is the rename-wrapping MCPServer, and
// the one keepTool filter withholds every tool the policy table hides (the GDPR
// erasure RPCs and the WIP insights SegmentUsers). Shared by newHandler and the
// registration unit test so both exercise the identical wiring.
func registerTools(srv mcpruntime.MCPServer, loopback http.Handler) {
	client := &loopbackClient{handler: loopback}
	filter := mcpruntime.WithToolFilter(keepTool)
	project := mcpruntime.WithExtraProperties(projectArg)

	sharedprojectsv1mcp.ForwardToConnectProjectsServiceClient(srv,
		sharedprojectsv1connect.NewProjectsServiceClient(client, loopbackBaseURL), filter)
	sharedannotationsv1mcp.ForwardToConnectAnnotationsServiceClient(srv,
		sharedannotationsv1connect.NewAnnotationsServiceClient(client, loopbackBaseURL), filter, project)
	sharedalertsv1mcp.ForwardToConnectAlertsServiceClient(srv,
		sharedalertsv1connect.NewAlertsServiceClient(client, loopbackBaseURL), filter, project)
	goalsv1mcp.ForwardToConnectGoalsServiceClient(srv,
		goalsv1connect.NewGoalsServiceClient(client, loopbackBaseURL), filter, project)
	savedeventsv1mcp.ForwardToConnectSavedEventsServiceClient(srv,
		savedeventsv1connect.NewSavedEventsServiceClient(client, loopbackBaseURL), filter, project)
	sharedideasv1mcp.ForwardToConnectIdeasServiceClient(srv,
		sharedideasv1connect.NewIdeasServiceClient(client, loopbackBaseURL), filter, project)
	sharedtrackinghealthv1mcp.ForwardToConnectTrackingHealthServiceClient(srv,
		sharedtrackinghealthv1connect.NewTrackingHealthServiceClient(client, loopbackBaseURL), filter, project)
	shareddashboardsv1mcp.ForwardToConnectDashboardsServiceClient(srv,
		shareddashboardsv1connect.NewDashboardsServiceClient(client, loopbackBaseURL), filter, project)
	insightsv1mcp.ForwardToConnectInsightsServiceClient(srv,
		insightsv1connect.NewInsightsServiceClient(client, loopbackBaseURL), filter, project)
	findingsv1mcp.ForwardToConnectFindingsServiceClient(srv,
		findingsv1connect.NewFindingsServiceClient(client, loopbackBaseURL), filter, project)
	activityv1mcp.ForwardToConnectActivityServiceClient(srv,
		activityv1connect.NewActivityServiceClient(client, loopbackBaseURL), filter, project)
	profilesv1mcp.ForwardToConnectProfilesServiceClient(srv,
		profilesv1connect.NewProfilesServiceClient(client, loopbackBaseURL), filter, project)
}
