package rpc

import (
	"fmt"
	"reflect"

	"github.com/pug-sh/pug/internal/app/server/rpc/authzspec"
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
)

// servedServices lists every RPC service mounted by the server (see start() in
// server.go), paired with its generated handler interface. servedProcedures
// derives the procedures from these by reflection, so adding, renaming or removing
// an RPC method is picked up automatically: no hand-kept list to drift. This is
// the authoritative procedure-level source for the "no RPC ships without an authz
// decision" contract, enforced at startup (AssertRegistryMatchesServedProcedures)
// and in CI (TestPermissionRegistryCoversAllProcedures).
var servedServices = []struct {
	name    string
	handler reflect.Type
}{
	{authv1connect.AuthServiceName, reflect.TypeFor[authv1connect.AuthServiceHandler]()},
	{publicdashboardsv1connect.SharedDashboardsServiceName, reflect.TypeFor[publicdashboardsv1connect.SharedDashboardsServiceHandler]()},
	{endpointv1connect.EndpointServiceName, reflect.TypeFor[endpointv1connect.EndpointServiceHandler]()},
	{protocolv1connect.ProtocolServiceName, reflect.TypeFor[protocolv1connect.ProtocolServiceHandler]()},
	{orgsv1connect.OrgsServiceName, reflect.TypeFor[orgsv1connect.OrgsServiceHandler]()},
	{projectsv1connect.ProjectsServiceName, reflect.TypeFor[projectsv1connect.ProjectsServiceHandler]()},
	{appverificationv1connect.AppVerificationServiceName, reflect.TypeFor[appverificationv1connect.AppVerificationServiceHandler]()},
	{annotationsv1connect.AnnotationsServiceName, reflect.TypeFor[annotationsv1connect.AnnotationsServiceHandler]()},
	{audiencesv1connect.AudiencesServiceName, reflect.TypeFor[audiencesv1connect.AudiencesServiceHandler]()},
	{dashboardsv1connect.DashboardsServiceName, reflect.TypeFor[dashboardsv1connect.DashboardsServiceHandler]()},
	{customersv1connect.CustomersServiceName, reflect.TypeFor[customersv1connect.CustomersServiceHandler]()},
	{mcpgrantsv1connect.MCPGrantsServiceName, reflect.TypeFor[mcpgrantsv1connect.MCPGrantsServiceHandler]()},
	{usagev1connect.UsageServiceName, reflect.TypeFor[usagev1connect.UsageServiceHandler]()},
	{billingv1connect.BillingServiceName, reflect.TypeFor[billingv1connect.BillingServiceHandler]()},
	{recordingsv1connect.RecordingsServiceName, reflect.TypeFor[recordingsv1connect.RecordingsServiceHandler]()},
	{alertsv1connect.AlertsServiceName, reflect.TypeFor[alertsv1connect.AlertsServiceHandler]()},
	{endpointsv1connect.EndpointsServiceName, reflect.TypeFor[endpointsv1connect.EndpointsServiceHandler]()},
	{ideasv1connect.IdeasServiceName, reflect.TypeFor[ideasv1connect.IdeasServiceHandler]()},
	{insightsharesv1connect.InsightSharesServiceName, reflect.TypeFor[insightsharesv1connect.InsightSharesServiceHandler]()},
	{trackinghealthv1connect.TrackingHealthServiceName, reflect.TypeFor[trackinghealthv1connect.TrackingHealthServiceHandler]()},
	{sharedprojectsv1connect.ProjectsServiceName, reflect.TypeFor[sharedprojectsv1connect.ProjectsServiceHandler]()},
	{sharedannotationsv1connect.AnnotationsServiceName, reflect.TypeFor[sharedannotationsv1connect.AnnotationsServiceHandler]()},
	{sharedalertsv1connect.AlertsServiceName, reflect.TypeFor[sharedalertsv1connect.AlertsServiceHandler]()},
	{goalsv1connect.GoalsServiceName, reflect.TypeFor[goalsv1connect.GoalsServiceHandler]()},
	{savedeventsv1connect.SavedEventsServiceName, reflect.TypeFor[savedeventsv1connect.SavedEventsServiceHandler]()},
	{sharedideasv1connect.IdeasServiceName, reflect.TypeFor[sharedideasv1connect.IdeasServiceHandler]()},
	{sharedtrackinghealthv1connect.TrackingHealthServiceName, reflect.TypeFor[sharedtrackinghealthv1connect.TrackingHealthServiceHandler]()},
	{shareddashboardsv1connect.DashboardsServiceName, reflect.TypeFor[shareddashboardsv1connect.DashboardsServiceHandler]()},
	{insightsv1connect.InsightsServiceName, reflect.TypeFor[insightsv1connect.InsightsServiceHandler]()},
	{findingsv1connect.FindingsServiceName, reflect.TypeFor[findingsv1connect.FindingsServiceHandler]()},
	{activityv1connect.ActivityServiceName, reflect.TypeFor[activityv1connect.ActivityServiceHandler]()},
	{profilesv1connect.ProfilesServiceName, reflect.TypeFor[profilesv1connect.ProfilesServiceHandler]()},
	{sdkprofilesv1connect.ProfilesSDKServiceName, reflect.TypeFor[sdkprofilesv1connect.ProfilesSDKServiceHandler]()},
	{eventsv1connect.EventsServiceName, reflect.TypeFor[eventsv1connect.EventsServiceHandler]()},
	{sdkrecordingsv1connect.RecordingsServiceName, reflect.TypeFor[sdkrecordingsv1connect.RecordingsServiceHandler]()},
}

// servedProcedures returns every RPC procedure the server can serve, derived by
// reflection from the servedServices handler interfaces (one method per
// procedure, named "/<service>/<Method>").
func servedProcedures() map[string]bool {
	procs := map[string]bool{}
	for _, svc := range servedServices {
		for method := range svc.handler.Methods() {
			procs["/"+svc.name+"/"+method.Name] = true
		}
	}
	return procs
}

// AssertRegistryMatchesServedProcedures verifies at the PROCEDURE level that the
// permission registry is exactly the set of served procedures, each carrying a
// real decision. server.start calls it so a method added to an already-mounted
// service (which the service-level assertServedServicesMatch cannot see) fails
// startup instead of relying on AuthzInterceptor's runtime fail-closed.
func AssertRegistryMatchesServedProcedures() error {
	return assertRegistryCoversProcedures(servedProcedures(), permissionRegistry)
}

// assertRegistryCoversProcedures is the pure, injectable core of the check: the
// two procedure sets must be equal in both directions, and every entry must be a
// decision some constructor built. Split out so the rejection paths are
// unit-tested with synthetic inputs.
func assertRegistryCoversProcedures(served map[string]bool, registry map[string]authzspec.Spec) error {
	for proc := range served {
		if _, ok := registry[proc]; !ok {
			return fmt.Errorf("server: served RPC %q has no permission-registry entry (no authz decision)", proc)
		}
	}
	for proc, spec := range registry {
		if !served[proc] {
			return fmt.Errorf("server: permission registry has stale entry %q (no such served RPC)", proc)
		}
		// A bare Spec{} is the one malformed entry the authzspec constructors cannot
		// prevent, and IsRoleGated reports false for it, so unlike a MISSING entry it
		// does not fail closed; the interceptor waves the RPC through unauthorized.
		if !spec.Defined() {
			return fmt.Errorf("server: permission registry entry %q is an undefined Spec (build it with an authzspec constructor)", proc)
		}
	}
	return nil
}
