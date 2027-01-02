package rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/pug-sh/pug/internal/app/server/rpc/authzspec"
	"github.com/pug-sh/pug/internal/apperr"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/correlation"
	customersv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/customers/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/customers/v1/customersv1connect"
	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1/orgsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func mustAuthorizer(t *testing.T) *authz.Authorizer {
	t.Helper()
	a, err := authz.NewAuthorizer()
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}
	return a
}

// apperrCode extracts a connect.Code from either an *apperr.Error (the authz
// path) or a plain *connect.Error: connect.CodeOf alone returns Unknown for the
// former.
func apperrCode(err error) connect.Code {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return ae.Code()
	}
	return connect.CodeOf(err)
}

// jwtProjectCtx is the JWT/customer path WITH an x-project-id project resolved:
// the principal a dashboard/shared RPC sees on the customer path.
func jwtProjectCtx() context.Context {
	return authn.SetInfo(context.Background(), &Principal{
		AuthType: AuthTypeJWT,
		Customer: &dbread.Customer{ID: "cust-1"},
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	})
}

// apiKeyCtx is the private-key path: a project but NO customer. The interceptor
// must skip the role gate here (coarse project scope).
func apiKeyCtx() context.Context {
	return authn.SetInfo(context.Background(), &Principal{
		AuthType: AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	})
}

// connectionCtx is an app connected over MCP: approved on a page that asked for everything, or on the first one.
func connectionCtx(fullAccess bool) context.Context {
	return authn.SetInfo(context.Background(), &Principal{
		AuthType:   AuthTypeMCPToken,
		Customer:   &dbread.Customer{ID: "cust-1"},
		Project:    &dbread.Project{ID: "proj-1", OrgID: "org-1"},
		GrantID:    "grant-1",
		FullAccess: fullAccess,
	})
}

// procReq is a request to procedure, which connect sets only on a request it received.
type procReq struct {
	connect.AnyRequest
	procedure string
}

func (r procReq) Spec() connect.Spec { return connect.Spec{Procedure: r.procedure} }

// msgReq builds an org-control request whose message carries org_id, for the
// orgFromMessage path (any such message works; the interceptor only reads
// GetOrgId()).
func msgReq(orgID string) connect.AnyRequest {
	return connect.NewRequest(orgsv1.ListMembersRequest_builder{OrgId: proto.String(orgID)}.Build())
}

// emptyReq builds a request whose message carries no org_id, fine for
// orgFromProject (org comes from the principal) and used to prove the
// orgFromMessage assertion fails closed.
func emptyReq() connect.AnyRequest { return connect.NewRequest(&emptypb.Empty{}) }

// reqFor returns a request appropriate to an entry's orgSource.
func reqFor(spec authzspec.Spec) connect.AnyRequest {
	if spec.OrgSource() == authzspec.OrgFromMessage {
		return msgReq("org-1")
	}
	return emptyReq()
}

// TestAuthorizeRoleGated covers the interceptor's per-call decision against the
// real policy with a faked role lookup (no infra), across both org sources.
func TestAuthorizeRoleGated(t *testing.T) {
	authorizer := mustAuthorizer(t)

	cases := []struct {
		name       string
		ctx        context.Context
		lookup     fakeRoleLookup
		req        connect.AnyRequest
		spec       authzspec.Spec
		wantCode   connect.Code // 0 means expect no error
		wantReason apperr.Reason
		// wantMessage is checked when set: an assistant passes some refusals on to its person.
		wantMessage string
	}{
		{
			name:   "api-key path skips the role gate even for a write",
			ctx:    apiKeyCtx(),
			lookup: fakeRoleLookup{err: errors.New("lookup must not be called on the api-key path")},
			req:    emptyReq(),
			spec:   authzspec.ProjGated(authz.ResourceProfile, authz.ActionDelete),
		},
		{
			name:     "api-key path is denied a change recorded under a person's name",
			ctx:      apiKeyCtx(),
			lookup:   fakeRoleLookup{err: errors.New("lookup must not be called on the api-key path")},
			req:      emptyReq(),
			spec:     authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonPersonRequired,
			wantMessage: "This connection uses a private key, which can read this but not change it, because the change would be " +
				"recorded under a person's name. Connect by signing in to Pug instead.",
		},
		{
			name:   "member may make a change recorded under their name",
			ctx:    jwtProjectCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleMember},
			req:    emptyReq(),
			spec:   authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate),
		},
		{
			name:     "viewer is denied a change recorded under their name",
			ctx:      jwtProjectCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:   "member's app may write what its approval covers",
			ctx:    connectionCtx(true),
			lookup: fakeRoleLookup{role: coreorgs.RoleMember},
			req:    emptyReq(),
			spec:   authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate),
		},
		{
			// Connecting again wouldn't help a viewer.
			name:     "viewer's app on the first approval is told of their role, not of the approval",
			ctx:      connectionCtx(false),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.PersonProjGated(authz.ResourceAnnotation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			// The coarse no-customer bypass is project-scoped only: an org-control
			// (orgFromMessage) RPC reached without a customer fails closed rather than
			// skipping the role gate. Those services are JWT-only, so this guards a
			// wiring regression (a control-plane RPC exposed over an API key).
			name:     "api-key path is denied an org-control (orgFromMessage) RPC; must not hit the coarse bypass",
			ctx:      apiKeyCtx(),
			lookup:   fakeRoleLookup{err: errors.New("lookup must not be called on the api-key path")},
			req:      msgReq("org-1"),
			spec:     authzspec.OrgGated(authz.ResourceInvitation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgNotAMember,
		},
		{
			name:     "no principal at all is unauthenticated",
			ctx:      context.Background(),
			lookup:   fakeRoleLookup{err: errors.New("lookup must not be called without a principal")},
			req:      emptyReq(),
			spec:     authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
			wantCode: connect.CodeUnauthenticated, wantReason: apperr.ReasonUnauthenticated,
		},
		{
			name:     "jwt customer without a project is unauthenticated (authzspec.OrgFromProject)",
			ctx:      customerCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
			wantCode: connect.CodeUnauthenticated, wantReason: apperr.ReasonUnauthenticated,
		},
		{
			name:   "viewer may read dashboards (authzspec.OrgFromProject)",
			ctx:    jwtProjectCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleViewer},
			req:    emptyReq(),
			spec:   authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
		},
		{
			name:     "viewer is denied dashboard create",
			ctx:      jwtProjectCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.ProjGated(authz.ResourceDashboard, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:   "member may erase profiles",
			ctx:    jwtProjectCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleMember},
			req:    emptyReq(),
			spec:   authzspec.ProjGated(authz.ResourceProfile, authz.ActionDelete),
		},
		{
			name:   "member may do what takes two permissions they have",
			ctx:    jwtProjectCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleMember},
			req:    emptyReq(),
			spec:   authzspec.ProjGatedByBoth(authz.ResourceIdea, authz.ActionRead, authz.ResourceProfile, authz.ActionDelete),
		},
		{
			name:     "viewer is denied what takes a second permission they lack",
			ctx:      jwtProjectCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.ProjGatedByBoth(authz.ResourceIdea, authz.ActionRead, authz.ResourceProfile, authz.ActionDelete),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:     "viewer is denied what takes a first permission they lack",
			ctx:      jwtProjectCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      emptyReq(),
			spec:     authzspec.ProjGatedByBoth(authz.ResourceProfile, authz.ActionDelete, authz.ResourceIdea, authz.ActionRead),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:     "member's app on the first approval is refused a change that is the second permission",
			ctx:      connectionCtx(false),
			lookup:   fakeRoleLookup{role: coreorgs.RoleMember},
			req:      emptyReq(),
			spec:     authzspec.ProjGatedByBoth(authz.ResourceIdea, authz.ActionRead, authz.ResourceProfile, authz.ActionDelete),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonMCPApprovalOutdated,
		},
		{
			name:     "non-member is denied (authzspec.OrgFromProject)",
			ctx:      jwtProjectCtx(),
			lookup:   fakeRoleLookup{err: coreorgs.ErrMemberNotFound},
			req:      emptyReq(),
			spec:     authzspec.ProjGated(authz.ResourceInsight, authz.ActionRead),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgNotAMember,
		},
		{
			name:     "orgFromMessage: viewer denied an admin-only invite",
			ctx:      customerCtx(), // no project: org comes from the message
			lookup:   fakeRoleLookup{role: coreorgs.RoleViewer},
			req:      msgReq("org-1"),
			spec:     authzspec.OrgGated(authz.ResourceInvitation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:     "orgFromMessage: member denied an admin-only invite",
			ctx:      customerCtx(),
			lookup:   fakeRoleLookup{role: coreorgs.RoleMember},
			req:      msgReq("org-1"),
			spec:     authzspec.OrgGated(authz.ResourceInvitation, authz.ActionCreate),
			wantCode: connect.CodePermissionDenied, wantReason: apperr.ReasonOrgRoleForbidden,
		},
		{
			name:   "orgFromMessage: admin allowed an invite",
			ctx:    customerCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleAdmin},
			req:    msgReq("org-1"),
			spec:   authzspec.OrgGated(authz.ResourceInvitation, authz.ActionCreate),
		},
		{
			name:   "orgFromMessage: viewer may read the member list",
			ctx:    customerCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleViewer},
			req:    msgReq("org-1"),
			spec:   authzspec.OrgGated(authz.ResourceMember, authz.ActionRead),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := authorizeRoleGated(tc.ctx, authorizer, tc.lookup, tc.req, tc.spec)
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("want no error, got %v", err)
				}
				return
			}
			var ae *apperr.Error
			if !errors.As(err, &ae) {
				t.Fatalf("want *apperr.Error, got %T (%v)", err, err)
			}
			if ae.Code() != tc.wantCode {
				t.Errorf("code = %v, want %v", ae.Code(), tc.wantCode)
			}
			if tc.wantReason != "" && ae.Reason() != tc.wantReason {
				t.Errorf("reason = %q, want %q", ae.Reason(), tc.wantReason)
			}
			if tc.wantMessage != "" && ae.Message() != tc.wantMessage {
				t.Errorf("message = %q, want %q", ae.Message(), tc.wantMessage)
			}
		})
	}
}

// TestResolveOrgID covers org resolution per orgSource, including the fail-closed
// paths a wiring bug would hit.
func TestResolveOrgID(t *testing.T) {
	withProject := &Principal{Project: &dbread.Project{OrgID: "org-1"}}
	noProject := &Principal{Customer: &dbread.Customer{ID: "cust-1"}}

	t.Run("orgFromProject returns the project's org", func(t *testing.T) {
		got, err := resolveOrgID(emptyReq(), withProject, authzspec.OrgFromProject)
		if err != nil || got != "org-1" {
			t.Fatalf("got (%q, %v), want (org-1, nil)", got, err)
		}
	})
	t.Run("orgFromProject without a project is unauthenticated", func(t *testing.T) {
		_, err := resolveOrgID(emptyReq(), noProject, authzspec.OrgFromProject)
		if apperrCode(err) != connect.CodeUnauthenticated {
			t.Fatalf("code = %v, want Unauthenticated", apperrCode(err))
		}
	})
	// A model reads the message, so it names the argument and the tool that fill it.
	t.Run("orgFromProject without a project tells an MCP token why", func(t *testing.T) {
		token := &Principal{AuthType: AuthTypeMCPToken, Customer: &dbread.Customer{ID: "cust-1"}, GrantID: "grant-1"}
		_, gated := resolveOrgID(emptyReq(), token, authzspec.OrgFromProject)
		// An RPC with no role gate finds out in its handler.
		_, ungated := MustGetPrincipalWithProject(authn.SetInfo(context.Background(), token))
		for _, err := range []error{gated, ungated} {
			if apperrCode(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "project_id is required") {
				t.Errorf("err = %v, want Unauthenticated asking for project_id", err)
			}
		}
	})
	t.Run("orgFromMessage reads org_id off the message", func(t *testing.T) {
		got, err := resolveOrgID(msgReq("org-9"), noProject, authzspec.OrgFromMessage)
		if err != nil || got != "org-9" {
			t.Fatalf("got (%q, %v), want (org-9, nil)", got, err)
		}
	})
	t.Run("orgFromMessage on a message without org_id fails closed (internal)", func(t *testing.T) {
		_, err := resolveOrgID(emptyReq(), noProject, authzspec.OrgFromMessage)
		if apperrCode(err) != connect.CodeInternal {
			t.Fatalf("code = %v, want Internal", apperrCode(err))
		}
	})
}

func TestAuthorizeRoleGatedSetsMessageOrgAsTenant(t *testing.T) {
	authorizer := mustAuthorizer(t)
	readMembers := authzspec.OrgGated(authz.ResourceMember, authz.ActionRead)

	fromProject := correlation.Tenant{OrgID: "org-1", ProjectID: "proj-1"}

	tests := []struct {
		name    string
		ctx     context.Context
		seed    correlation.Tenant
		lookup  fakeRoleLookup
		spec    authzspec.Spec
		wantErr bool
		want    correlation.Tenant
	}{
		{
			name:   "authorized org-scoped RPC names the message's org",
			ctx:    customerCtx(),
			lookup: fakeRoleLookup{role: coreorgs.RoleViewer},
			spec:   readMembers,
			want:   correlation.Tenant{OrgID: "org-9"},
		},
		{
			name:    "refused org is never named",
			ctx:     customerCtx(),
			lookup:  fakeRoleLookup{err: coreorgs.ErrMemberNotFound},
			spec:    readMembers,
			wantErr: true,
		},
		{
			name:   "project-scoped RPC keeps the principal's tenant",
			ctx:    jwtProjectCtx(),
			seed:   fromProject,
			lookup: fakeRoleLookup{role: coreorgs.RoleViewer},
			spec:   authzspec.ProjGated(authz.ResourceDashboard, authz.ActionRead),
			want:   fromProject,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := correlation.WithTenant(tt.ctx)
			correlation.SetTenant(ctx, tt.seed)
			err := authorizeRoleGated(ctx, authorizer, tt.lookup, msgReq("org-9"), tt.spec)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got := correlation.TenantFromContext(ctx); got != tt.want {
				t.Errorf("tenant = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestAuthzInterceptorRegistryEntriesEnforced ties the registry to the runtime:
// for EVERY domainRoleGated entry it asserts the recorded (resource, action),
// when enforced, (a) lets an admin through, (b) denies a non-member, (c) denies a
// viewer on writes (viewer is the read-only floor), and (d) never allows a viewer
// where it denies a member (no privilege inversion). This is the guarantee that
// makes the registry the source of truth: every role-gated RPC is gated and a
// drifted (resource, action) is caught here, not in production.
func TestAuthzInterceptorRegistryEntriesEnforced(t *testing.T) {
	authorizer := mustAuthorizer(t)

	got := 0
	for proc, spec := range permissionRegistry {
		if !spec.IsRoleGated() {
			continue
		}
		got++
		req := reqFor(spec)

		// (a) admin holds every permission.
		if err := authorizeRoleGated(jwtProjectCtx(), authorizer,
			fakeRoleLookup{role: coreorgs.RoleAdmin}, req, spec); err != nil {
			t.Errorf("%s: admin denied %s:%s (%v)", proc, spec.Resource(), spec.Action(), err)
		}

		// (b) a non-member is always denied ORG_NOT_A_MEMBER.
		nmErr := authorizeRoleGated(jwtProjectCtx(), authorizer,
			fakeRoleLookup{err: coreorgs.ErrMemberNotFound}, req, spec)
		var ae *apperr.Error
		if !errors.As(nmErr, &ae) || ae.Code() != connect.CodePermissionDenied || ae.Reason() != apperr.ReasonOrgNotAMember {
			t.Errorf("%s: non-member not denied ORG_NOT_A_MEMBER (got %v)", proc, nmErr)
		}

		viewerOK := authorizeRoleGated(jwtProjectCtx(), authorizer,
			fakeRoleLookup{role: coreorgs.RoleViewer}, req, spec) == nil
		memberOK := authorizeRoleGated(jwtProjectCtx(), authorizer,
			fakeRoleLookup{role: coreorgs.RoleMember}, req, spec) == nil

		// (c) viewer is read-only: it must hold NO write anywhere.
		if spec.Action() != authz.ActionRead && viewerOK {
			t.Errorf("%s: viewer allowed write %s:%s; viewer must be read-only", proc, spec.Resource(), spec.Action())
		}
		// (d) no privilege inversion: a higher role is never more restricted.
		if viewerOK && !memberOK {
			t.Errorf("%s: viewer allowed but member denied %s:%s: privilege inversion", proc, spec.Resource(), spec.Action())
		}
	}

	if got == 0 {
		t.Fatal("no domainRoleGated entries found; is the registry empty?")
	}
}

// Journeys name people, so whoever lists them has to be allowed to read profiles, should a role ever not be.
func TestJourneysTakeTheRightToReadProfiles(t *testing.T) {
	spec := permissionRegistry["/dashboard.ideas.v1.IdeasService/ListJourneys"]
	if resource, action, ok := spec.Also(); !ok || resource != authz.ResourceProfile || action != authz.ActionRead {
		t.Errorf("beside ideas they take (%q, %q, %v), want to read profiles", resource, action, ok)
	}
}

// TestRoleGatedAdminOnlyRPCs pins the admin-only control-plane RPCs: a member is
// denied and an admin allowed. adminOnly is an INDEPENDENT oracle (separate from
// the policy), so a (resource, action) drift that downgrades one of these to
// member-accessible is caught, which the generic monotonicity check in the test
// above cannot, since it does not know an RPC's intended privilege level.
//
// The loop iterates the whole registry so the oracle is checked for completeness
// in BOTH directions: a listed RPC that stops denying members fails, and an
// UNLISTED role-gated RPC that denies a member fails too (a new admin-only RPC
// must be added here, not silently escape the oracle). A trailing pass catches a
// listed proc that is not a real role-gated entry (a typo or removed RPC).
// Every other oracle in this file iterates the registry and `continue`s on
// !IsRoleGated, so downgrading an entry (OrgGated to SelfRead(), say) does not fail
// a check, it REMOVES the RPC from every check. Nothing else notices, and the RPC
// silently becomes callable by any signed-in customer with a caller-supplied
// org_id.
//
// This is the one oracle that names the role-gated set outright, so a downgrade
// has to be a deliberate edit here rather than a side effect somewhere else.
// Checked in both directions: a listed RPC that stops being role-gated fails, and
// a newly role-gated RPC missing from the list fails too.
func TestRoleGatedRPCsAreGated(t *testing.T) {
	roleGated := map[string]bool{
		"/dashboard.appverification.v1.AppVerificationService/Create": true,
		"/dashboard.appverification.v1.AppVerificationService/Get":    true,
		"/dashboard.appverification.v1.AppVerificationService/List":   true,
		"/dashboard.appverification.v1.AppVerificationService/Revoke": true,
		"/dashboard.orgs.v1.OrgsService/Get":                          true,
		"/dashboard.orgs.v1.OrgsService/ListMembers":                  true,
		"/dashboard.orgs.v1.OrgsService/UpdateDisplayName":            true,
		"/dashboard.orgs.v1.OrgsService/InviteMember":                 true,
		"/dashboard.orgs.v1.OrgsService/ResendInvite":                 true,
		"/dashboard.orgs.v1.OrgsService/RevokeInvite":                 true,
		"/dashboard.orgs.v1.OrgsService/ListInvitations":              true,
		"/dashboard.orgs.v1.OrgsService/RemoveMember":                 true,
		"/dashboard.orgs.v1.OrgsService/UpdateMemberRole":             true,
		"/dashboard.orgs.v1.OrgsService/ListDomains":                  true,
		"/dashboard.orgs.v1.OrgsService/SetDomainSettings":            true,
		"/dashboard.orgs.v1.OrgsService/AddDomain":                    true,
		"/dashboard.orgs.v1.OrgsService/VerifyDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/RemoveDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/UpdateDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/ListSSOConnections":           true,
		"/dashboard.orgs.v1.OrgsService/SetSSOConnection":             true,
		"/dashboard.orgs.v1.OrgsService/DeleteSSOConnection":          true,
		"/dashboard.projects.v1.ProjectsService/BatchGet":             true,
		"/dashboard.projects.v1.ProjectsService/Create":               true,
		"/dashboard.projects.v1.ProjectsService/Delete":               true,
		"/dashboard.projects.v1.ProjectsService/UpdateMeta":           true,
		"/dashboard.projects.v1.ProjectsService/UpdateFCMServiceJSON": true,
		"/dashboard.projects.v1.ProjectsService/ListApiKeys":          true,
		"/dashboard.projects.v1.ProjectsService/CreateApiKey":         true,
		"/dashboard.projects.v1.ProjectsService/DeleteApiKey":         true,
		"/dashboard.annotations.v1.AnnotationsService/List":           true,
		"/dashboard.annotations.v1.AnnotationsService/Create":         true,
		"/dashboard.annotations.v1.AnnotationsService/Update":         true,
		"/dashboard.annotations.v1.AnnotationsService/Delete":         true,
		"/dashboard.annotations.v1.AnnotationsService/Compare":        true,
		"/dashboard.audiences.v1.AudiencesService/Create":             true,
		"/dashboard.audiences.v1.AudiencesService/Get":                true,
		"/dashboard.audiences.v1.AudiencesService/List":               true,
		"/dashboard.audiences.v1.AudiencesService/Update":             true,
		"/dashboard.audiences.v1.AudiencesService/Delete":             true,
		"/dashboard.audiences.v1.AudiencesService/Preview":            true,
		"/dashboard.dashboards.v1.DashboardsService/Get":              true,
		"/dashboard.dashboards.v1.DashboardsService/List":             true,
		"/dashboard.dashboards.v1.DashboardsService/QueryDashboard":   true,
		"/dashboard.dashboards.v1.DashboardsService/Create":           true,
		"/dashboard.dashboards.v1.DashboardsService/Update":           true,
		"/dashboard.dashboards.v1.DashboardsService/Delete":           true,
		"/dashboard.dashboards.v1.DashboardsService/Upsert":           true,
		"/dashboard.dashboards.v1.DashboardsService/AddTiles":         true,
		"/dashboard.usage.v1.UsageService/GetUsage":                   true,
		"/dashboard.billing.v1.BillingService/GetBillingStatus":       true,
		"/dashboard.billing.v1.BillingService/ConfirmCheckout":        true,
		"/dashboard.billing.v1.BillingService/CreateCheckoutSession":  true,
		"/dashboard.billing.v1.BillingService/CreatePortalSession":    true,
		"/dashboard.billing.v1.BillingService/ListPlans":              true,
		"/shared.annotations.v1.AnnotationsService/List":              true,
		"/shared.annotations.v1.AnnotationsService/Create":            true,
		"/shared.annotations.v1.AnnotationsService/Update":            true,
		"/shared.annotations.v1.AnnotationsService/Delete":            true,
		"/shared.goals.v1.GoalsService/List":                          true,
		"/shared.goals.v1.GoalsService/Suggest":                       true,
		"/shared.goals.v1.GoalsService/Preview":                       true,
		"/shared.goals.v1.GoalsService/Create":                        true,
		"/shared.goals.v1.GoalsService/Update":                        true,
		"/shared.goals.v1.GoalsService/Delete":                        true,
		"/shared.savedevents.v1.SavedEventsService/List":              true,
		"/shared.savedevents.v1.SavedEventsService/Preview":           true,
		"/shared.savedevents.v1.SavedEventsService/Create":            true,
		"/shared.savedevents.v1.SavedEventsService/Update":            true,
		"/shared.savedevents.v1.SavedEventsService/Delete":            true,
		"/shared.ideas.v1.IdeasService/List":                          true,
		"/shared.dashboards.v1.DashboardsService/List":                true,
		"/shared.dashboards.v1.DashboardsService/Get":                 true,
		"/shared.dashboards.v1.DashboardsService/Upsert":              true,
		"/shared.insights.v1.InsightsService/Query":                   true,
		"/shared.insights.v1.InsightsService/SegmentUsers":            true,
		"/shared.insights.v1.InsightsService/GetFilterSchema":         true,
		"/shared.insights.v1.InsightsService/GetPropertyValues":       true,
		"/shared.insights.v1.InsightsService/GetGuide":                true,
		"/shared.findings.v1.FindingsService/Explain":                 true,
		"/shared.findings.v1.FindingsService/SummarizeWeek":           true,
		"/shared.activity.v1.ActivityService/GetActivityFeed":         true,
		"/shared.activity.v1.ActivityService/GetEventExplorer":        true,
		"/shared.activity.v1.ActivityService/GetFilterSchema":         true,
		"/shared.activity.v1.ActivityService/GetPropertyValues":       true,
		"/shared.activity.v1.ActivityService/GetActivityHeatmap":      true,
		"/shared.activity.v1.ActivityService/GetProfileSessions":      true,
		"/shared.activity.v1.ActivityService/GetProfileStats":         true,
		"/shared.profiles.v1.ProfilesService/Get":                     true,
		"/shared.profiles.v1.ProfilesService/GetByExternalId":         true,
		"/shared.profiles.v1.ProfilesService/List":                    true,
		"/shared.profiles.v1.ProfilesService/GetDeletionRequest":      true,
		"/shared.profiles.v1.ProfilesService/Delete":                  true,
		"/shared.profiles.v1.ProfilesService/DeleteDataSubject":       true,

		"/dashboard.ideas.v1.IdeasService/List":         true,
		"/dashboard.ideas.v1.IdeasService/Create":       true,
		"/dashboard.ideas.v1.IdeasService/Update":       true,
		"/dashboard.ideas.v1.IdeasService/Delete":       true,
		"/dashboard.ideas.v1.IdeasService/Test":         true,
		"/dashboard.ideas.v1.IdeasService/StartTry":     true,
		"/dashboard.ideas.v1.IdeasService/StopTry":      true,
		"/dashboard.ideas.v1.IdeasService/ListJourneys": true,
		"/dashboard.ideas.v1.IdeasService/ListSearches": true,
		"/dashboard.ideas.v1.IdeasService/Get":          true,

		"/dashboard.endpoints.v1.EndpointsService/List":   true,
		"/dashboard.endpoints.v1.EndpointsService/Create": true,
		"/dashboard.endpoints.v1.EndpointsService/Delete": true,
		"/dashboard.endpoints.v1.EndpointsService/Check":  true,

		"/dashboard.insightshares.v1.InsightSharesService/List":   true,
		"/dashboard.insightshares.v1.InsightSharesService/Create": true,
		"/dashboard.insightshares.v1.InsightSharesService/Update": true,
		"/dashboard.insightshares.v1.InsightSharesService/Delete": true,

		"/dashboard.trackinghealth.v1.TrackingHealthService/GetTrackingHealth": true,
		"/shared.trackinghealth.v1.TrackingHealthService/GetTrackingHealth":    true,

		"/dashboard.recordings.v1.RecordingsService/GetRecordingStatus":  true,
		"/dashboard.recordings.v1.RecordingsService/ListRecordings":      true,
		"/dashboard.recordings.v1.RecordingsService/GetRecording":        true,
		"/dashboard.recordings.v1.RecordingsService/ListRecordingChunks": true,
		"/dashboard.recordings.v1.RecordingsService/EstimateRecordings":  true,
	}

	for proc := range roleGated {
		spec, ok := permissionRegistry[proc]
		if !ok {
			t.Errorf("%s: listed as role-gated but has no registry entry", proc)
			continue
		}
		if !spec.IsRoleGated() {
			t.Errorf("%s: DOWNGRADED: listed as role-gated but its registry entry no longer is, "+
				"so every role oracle now skips it", proc)
		}
	}

	for proc, spec := range permissionRegistry {
		if spec.IsRoleGated() && !roleGated[proc] {
			t.Errorf("%s: role-gated but not listed; add it here so a later downgrade is caught", proc)
		}
	}
}

func TestAppVerificationAuthRejectsNonJWT(t *testing.T) {
	authorizer := mustAuthorizer(t)
	principals := map[string]*Principal{
		"private key": {
			AuthType: AuthTypePrivateKey,
			Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
		},
		"SDK key": {
			AuthType: AuthTypePublicKey,
			Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
		},
		"MCP token with an admin customer": {
			AuthType: AuthTypeMCPToken,
			Customer: &dbread.Customer{ID: "cust-1"},
			Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
		},
	}
	for _, method := range []string{"Create", "Get", "List", "Revoke"} {
		procedure := "/dashboard.appverification.v1.AppVerificationService/" + method
		spec, ok := permissionRegistry[procedure]
		if !ok {
			t.Errorf("no decision for %s", procedure)
			continue
		}
		for name, principal := range principals {
			t.Run(method+"/"+name, func(t *testing.T) {
				ctx := authn.SetInfo(t.Context(), principal)
				err := authorizeRoleGated(ctx, authorizer, fakeRoleLookup{role: coreorgs.RoleAdmin}, emptyReq(), spec)
				if apperrCode(err) != connect.CodeUnauthenticated {
					t.Fatalf("error = %v, want Unauthenticated", err)
				}
			})
		}
	}
}

func TestRoleGatedAdminOnlyRPCs(t *testing.T) {
	authorizer := mustAuthorizer(t)

	adminOnly := map[string]bool{
		"/dashboard.appverification.v1.AppVerificationService/Create": true,
		"/dashboard.appverification.v1.AppVerificationService/Get":    true,
		"/dashboard.appverification.v1.AppVerificationService/List":   true,
		"/dashboard.appverification.v1.AppVerificationService/Revoke": true,
		"/dashboard.endpoints.v1.EndpointsService/Check":              true,
		"/dashboard.endpoints.v1.EndpointsService/Create":             true,
		"/dashboard.endpoints.v1.EndpointsService/Delete":             true,
		"/dashboard.orgs.v1.OrgsService/UpdateDisplayName":            true,
		"/dashboard.orgs.v1.OrgsService/InviteMember":                 true,
		"/dashboard.orgs.v1.OrgsService/ResendInvite":                 true,
		"/dashboard.orgs.v1.OrgsService/RevokeInvite":                 true,
		"/dashboard.orgs.v1.OrgsService/ListInvitations":              true,
		"/dashboard.orgs.v1.OrgsService/RemoveMember":                 true,
		"/dashboard.orgs.v1.OrgsService/UpdateMemberRole":             true,
		"/dashboard.orgs.v1.OrgsService/ListDomains":                  true,
		"/dashboard.orgs.v1.OrgsService/SetDomainSettings":            true,
		"/dashboard.orgs.v1.OrgsService/AddDomain":                    true,
		"/dashboard.orgs.v1.OrgsService/VerifyDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/RemoveDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/UpdateDomain":                 true,
		"/dashboard.orgs.v1.OrgsService/ListSSOConnections":           true,
		"/dashboard.orgs.v1.OrgsService/SetSSOConnection":             true,
		"/dashboard.orgs.v1.OrgsService/DeleteSSOConnection":          true,
		"/dashboard.projects.v1.ProjectsService/Create":               true,
		"/dashboard.projects.v1.ProjectsService/Delete":               true,
		"/dashboard.projects.v1.ProjectsService/UpdateMeta":           true,
		"/dashboard.projects.v1.ProjectsService/UpdateFCMServiceJSON": true,
		"/dashboard.projects.v1.ProjectsService/CreateApiKey":         true,
		"/dashboard.projects.v1.ProjectsService/DeleteApiKey":         true,
		// The quota banner stays on the viewer floor; starting a checkout is
		// spending money, and the portal reaches invoices.
		"/dashboard.billing.v1.BillingService/ConfirmCheckout":       true,
		"/dashboard.billing.v1.BillingService/CreateCheckoutSession": true,
		"/dashboard.billing.v1.BillingService/CreatePortalSession":   true,
	}

	for proc, spec := range permissionRegistry {
		if !spec.IsRoleGated() {
			continue
		}
		req := reqFor(spec)
		memberErr := authorizeRoleGated(jwtProjectCtx(), authorizer,
			fakeRoleLookup{role: coreorgs.RoleMember}, req, spec)

		if adminOnly[proc] {
			if apperrCode(memberErr) != connect.CodePermissionDenied {
				t.Errorf("%s: member NOT denied (got %v); this admin-only RPC must reject a member", proc, memberErr)
			}
			if err := authorizeRoleGated(jwtProjectCtx(), authorizer,
				fakeRoleLookup{role: coreorgs.RoleAdmin}, req, spec); err != nil {
				t.Errorf("%s: admin denied (%v); this admin-only RPC must allow an admin", proc, err)
			}
			continue
		}

		// Completeness: a role-gated RPC that denies a member but is NOT listed is a
		// new admin-only RPC missing from adminOnly (or one that is wrongly gated).
		if memberErr != nil {
			t.Errorf("%s: denies a member but is not in adminOnly; add it there (or it is wrongly gated)", proc)
		}
	}

	// Every listed proc must be a real role-gated registry entry (catch a typo or a
	// removed RPC left behind in adminOnly).
	for proc := range adminOnly {
		if spec, ok := permissionRegistry[proc]; !ok || !spec.IsRoleGated() {
			t.Errorf("%s: listed in adminOnly but is not a role-gated registry entry", proc)
		}
	}
}

// Over a connection or in the app, a viewer reads dashboards, and a
// member also creates and edits them.
func TestDashboardsRoles(t *testing.T) {
	authorizer := mustAuthorizer(t)
	for _, tc := range []struct {
		proc string
		role coreorgs.Role
		want bool
	}{
		{"/shared.dashboards.v1.DashboardsService/List", coreorgs.RoleViewer, true},
		{"/shared.dashboards.v1.DashboardsService/Get", coreorgs.RoleViewer, true},
		{"/shared.dashboards.v1.DashboardsService/Upsert", coreorgs.RoleViewer, false},
		{"/shared.dashboards.v1.DashboardsService/Upsert", coreorgs.RoleMember, true},
		{"/dashboard.dashboards.v1.DashboardsService/AddTiles", coreorgs.RoleViewer, false},
		{"/dashboard.dashboards.v1.DashboardsService/AddTiles", coreorgs.RoleMember, true},
	} {
		spec := permissionRegistry[tc.proc]
		err := authorizeRoleGated(jwtProjectCtx(), authorizer, fakeRoleLookup{role: tc.role}, reqFor(spec), spec)
		if tc.want && err != nil {
			t.Errorf("%s as %s: denied (%v)", tc.proc, tc.role, err)
		}
		if ae, ok := errors.AsType[*apperr.Error](err); !tc.want && (!ok || ae.Reason() != apperr.ReasonOrgRoleForbidden) {
			t.Errorf("%s as %s: got %v, want ORG_ROLE_FORBIDDEN", tc.proc, tc.role, err)
		}
	}
}

// TestAuthzInterceptorFailsClosedOnUnknownProcedure pins the runtime fail-closed
// backstop: a procedure with NO permissionRegistry entry is DENIED (CodeInternal)
// and never reaches next. TestPermissionRegistryCoversAllProcedures keeps the
// registry complete, so this only fires for a procedure that shipped without an
// authz decision, including a new procedure added to an already-mounted service,
// which the service-level startup check (assertServedServicesMatch) does not catch.
// The interceptor refuses to serve it rather than passing it through with
// authentication but no authorization.
//
// A client-built request's Spec().Procedure is "" (connect populates it only during
// real dispatch, and the field is unexported so a test cannot set it); "" is absent
// from the registry, so it is a faithful stand-in for an unregistered procedure.
func TestAuthzInterceptorFailsClosedOnUnknownProcedure(t *testing.T) {
	authorizer := mustAuthorizer(t)

	called := false
	next := connect.UnaryFunc(func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		called = true
		return connect.NewResponse(&emptypb.Empty{}), nil
	})
	req := connect.NewRequest(&emptypb.Empty{})
	wrapped := AuthzInterceptor(authorizer, fakeRoleLookup{err: errors.New("lookup must not be called")})(next)

	_, err := wrapped(jwtProjectCtx(), req)
	if apperrCode(err) != connect.CodeInternal {
		t.Fatalf("code = %v, want Internal (an unregistered procedure must fail closed)", apperrCode(err))
	}
	if called {
		t.Fatal("next was called for an unregistered procedure; the interceptor must fail closed")
	}
}

// The first consent page said an app could read, and create and edit dashboards, and couldn't change anything else. An
// app approved there stays at that, whatever pug adds, until its person approves a page that asks for more.
func TestFirstApprovalCovers(t *testing.T) {
	const dashboards = "/shared.dashboards.v1.DashboardsService/Upsert"
	next := connect.UnaryFunc(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
		return connect.NewResponse(&emptypb.Empty{}), nil
	})
	call := AuthzInterceptor(mustAuthorizer(t), fakeRoleLookup{role: coreorgs.RoleAdmin})(next)
	refused := 0
	for proc, spec := range permissionRegistry {
		if spec.IsJWTOnly() {
			continue
		}
		req := procReq{reqFor(spec), proc}
		if _, err := call(connectionCtx(true), req); err != nil {
			t.Errorf("%s with full access: %v, want it allowed", proc, err)
		}
		_, err := call(connectionCtx(false), req)
		if read := !spec.IsSelfWrite() && (!spec.IsRoleGated() || spec.Action() == authz.ActionRead); read || proc == dashboards {
			if err != nil {
				t.Errorf("%s on the first approval: %v, want it allowed", proc, err)
			}
			continue
		}
		refused++
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Code() != connect.CodePermissionDenied || ae.Reason() != apperr.ReasonMCPApprovalOutdated ||
			ae.Message() != "This connection was approved before Pug let apps do this. Ask the person to disconnect Pug in this app and connect it again." {
			t.Errorf("%s on the first approval: %v, want %s and how to approve it", proc, err, apperr.ReasonMCPApprovalOutdated)
		}
	}
	if refused == 0 {
		t.Fatal("the registry has no write the first approval left out")
	}
}

// TestSelfWriteRPCs names every RPC that is not role-gated and whether it is a
// self-write, which AuthzInterceptor refuses for the demo account. A new
// self-service write registered as SelfRead would otherwise skip that refusal.
func TestSelfWriteRPCs(t *testing.T) {
	selfWrite := map[string]bool{
		"/public.auth.v1.AuthService/SignInWithEmail":                    false,
		"/public.auth.v1.AuthService/RequestMagicLink":                   false,
		"/public.auth.v1.AuthService/DescribeMagicLink":                  false,
		"/public.auth.v1.AuthService/CompleteMagicLink":                  false,
		"/public.auth.v1.AuthService/CompleteOIDCSignIn":                 false,
		"/public.auth.v1.AuthService/GetAuthConfig":                      false,
		"/public.auth.v1.AuthService/RefreshSession":                     false,
		"/public.auth.v1.AuthService/SignOut":                            false,
		"/public.auth.v1.AuthService/DiscoverSignIn":                     false,
		"/public.auth.v1.AuthService/DemoSignIn":                         false,
		"/public.dashboards.v1.SharedDashboardsService/Query":            false,
		"/public.dashboards.v1.SharedDashboardsService/Unlock":           false,
		"/public.protocol.v1.ProtocolService/CheckCompatibility":         false,
		"/public.endpoint.v1.EndpointService/Check":                      false,
		"/dashboard.orgs.v1.OrgsService/List":                            false,
		"/dashboard.orgs.v1.OrgsService/Create":                          true,
		"/dashboard.orgs.v1.OrgsService/Leave":                           true,
		"/dashboard.projects.v1.ProjectsService/Get":                     false,
		"/dashboard.customers.v1.CustomersService/GetMe":                 false,
		"/dashboard.customers.v1.CustomersService/SetPassword":           true,
		"/dashboard.mcpgrants.v1.MCPGrantsService/DescribeAuthorization": false,
		"/dashboard.mcpgrants.v1.MCPGrantsService/ApproveAuthorization":  true,
		"/dashboard.mcpgrants.v1.MCPGrantsService/ListGrants":            false,
		"/dashboard.mcpgrants.v1.MCPGrantsService/RevokeGrant":           true,
		"/dashboard.alerts.v1.AlertsService/GetSubscription":             false,
		"/dashboard.alerts.v1.AlertsService/UpdateSubscription":          true,
		"/shared.projects.v1.ProjectsService/List":                       false,
		"/shared.alerts.v1.AlertsService/ListSubscriptions":              false,
		"/shared.alerts.v1.AlertsService/UpdateSubscription":             true,
		"/sdk.profiles.v1.ProfilesSDKService/Identify":                   false,
		"/sdk.profiles.v1.ProfilesSDKService/BatchIdentify":              false,
		"/sdk.events.v1.EventsService/BatchCreate":                       false,
		"/sdk.recordings.v1.RecordingsService/GetRecordingSettings":      false,
		"/sdk.recordings.v1.RecordingsService/UploadRecordingChunk":      false,
	}

	for proc, want := range selfWrite {
		spec, ok := permissionRegistry[proc]
		if !ok || spec.IsRoleGated() {
			t.Errorf("%s: listed but not a non-role-gated registry entry", proc)
			continue
		}
		if spec.IsSelfWrite() != want {
			t.Errorf("%s: IsSelfWrite = %v, want %v", proc, spec.IsSelfWrite(), want)
		}
	}

	for proc, spec := range permissionRegistry {
		if _, ok := selfWrite[proc]; !ok && !spec.IsRoleGated() {
			t.Errorf("%s: not role-gated and not listed; add it here, deciding whether it is a self-write", proc)
		}
	}
}

// TestDemoAccountsDecideLikeAViewer pins that a demo account's stored role is
// ignored: stored as admin, it gets exactly a viewer's decision on every
// role-gated RPC. Comparing whole decisions, rather than one admin-only write,
// is what catches a demo account treated as a member.
func TestDemoAccountsDecideLikeAViewer(t *testing.T) {
	authorizer := mustAuthorizer(t)
	for _, email := range []string{coreauth.DemoViewerEmail, coreauth.DemoUserEmail} {
		demo := authn.SetInfo(context.Background(), &Principal{
			AuthType: AuthTypeJWT,
			Customer: &dbread.Customer{ID: "cust-demo", Email: email},
			Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
		})
		for proc, spec := range permissionRegistry {
			if !spec.IsRoleGated() {
				continue
			}
			req := reqFor(spec)
			viewer := authorizeRoleGated(jwtProjectCtx(), authorizer, fakeRoleLookup{role: coreorgs.RoleViewer}, req, spec) == nil
			got := authorizeRoleGated(demo, authorizer, fakeRoleLookup{role: coreorgs.RoleAdmin}, req, spec) == nil
			if got != viewer {
				t.Errorf("%s %s: allowed = %v, a viewer is allowed = %v", email, proc, got, viewer)
			}
		}
	}
}

// Anyone can sign in as the demo viewer, and the demo user's password was once
// published, so both accounts' self-writes are refused; their reads, and everyone
// else's writes, reach the handler.
func TestAuthzInterceptorRefusesDemoSelfWrites(t *testing.T) {
	for _, tc := range []struct {
		email string
		demo  bool
	}{
		{coreauth.DemoViewerEmail, true},
		{strings.ToUpper(coreauth.DemoViewerEmail), true},
		{coreauth.DemoUserEmail, true},
		{strings.ToUpper(coreauth.DemoUserEmail), true},
		{"someone@example.com", false},
	} {
		t.Run(tc.email, func(t *testing.T) {
			setPrincipal := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
				return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					return next(authn.SetInfo(ctx, &Principal{
						AuthType: AuthTypeJWT,
						Customer: &dbread.Customer{ID: "cust-1", Email: tc.email},
					}), req)
				}
			})
			var reached atomic.Bool
			record := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
				return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					reached.Store(true)
					return next(ctx, req)
				}
			})
			opts := connect.WithInterceptors(ErrorInterceptor(), setPrincipal,
				AuthzInterceptor(mustAuthorizer(t), fakeRoleLookup{err: errors.New("lookup must not be called")}), record)
			mux := http.NewServeMux()
			mux.Handle(orgsv1connect.NewOrgsServiceHandler(orgsv1connect.UnimplementedOrgsServiceHandler{}, opts))
			mux.Handle(customersv1connect.NewCustomersServiceHandler(customersv1connect.UnimplementedCustomersServiceHandler{}, opts))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			orgs := orgsv1connect.NewOrgsServiceClient(srv.Client(), srv.URL)
			customers := customersv1connect.NewCustomersServiceClient(srv.Client(), srv.URL)

			ctx := t.Context()
			for _, c := range []struct {
				name  string
				write bool
				call  func() error
			}{
				{"Create", true, func() error {
					_, err := orgs.Create(ctx, connect.NewRequest(&orgsv1.CreateRequest{}))
					return err
				}},
				{"Leave", true, func() error {
					_, err := orgs.Leave(ctx, connect.NewRequest(&orgsv1.LeaveRequest{}))
					return err
				}},
				{"SetPassword", true, func() error {
					_, err := customers.SetPassword(ctx, connect.NewRequest(&customersv1.SetPasswordRequest{}))
					return err
				}},
				{"List", false, func() error {
					_, err := orgs.List(ctx, connect.NewRequest(&orgsv1.ListRequest{}))
					return err
				}},
				{"GetMe", false, func() error {
					_, err := customers.GetMe(ctx, connect.NewRequest(&customersv1.GetMeRequest{}))
					return err
				}},
			} {
				want := connect.CodeUnimplemented
				if tc.demo && c.write {
					want = connect.CodePermissionDenied
				}
				if got := connect.CodeOf(c.call()); got != want {
					t.Errorf("%s: code = %v, want %v", c.name, got, want)
				}
				if got := reached.Swap(false); got != (want == connect.CodeUnimplemented) {
					t.Errorf("%s: handler reached = %v", c.name, got)
				}
			}
		})
	}
}

// TestStreamingRPCsNeedOnlyMembership: AuthzInterceptor gates unary RPCs only, so a
// streaming RPC is safe only as a project read every role may make.
func TestStreamingRPCsNeedOnlyMembership(t *testing.T) {
	authorizer := mustAuthorizer(t)
	for _, svc := range servedServices {
		for method := range svc.handler.Methods() {
			if method.Type.NumOut() != 1 { // a streaming handler returns only an error
				continue
			}
			proc := "/" + svc.name + "/" + method.Name
			spec := permissionRegistry[proc]
			ok, err := authorizer.Authorize(coreorgs.RoleViewer.String(), spec.Resource(), spec.Action())
			if err != nil || !ok || spec.OrgSource() != authzspec.OrgFromProject {
				t.Errorf("streaming RPC %s needs more than project membership, which AuthzInterceptor cannot enforce", proc)
			}
		}
	}
}
