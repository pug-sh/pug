package rpc

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/app/server/rpc/authzspec"
	"github.com/pug-sh/pug/internal/apperr"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	"github.com/pug-sh/pug/internal/deps/telemetry"
)

// AuthzInterceptor is the single authorization gate. For every unary role-gated
// procedure in permissionRegistry it resolves the caller's org role and enforces
// the recorded (resource, action) against the shared authz policy. Any other
// registered procedure passes through untouched, except a self-write by a demo
// account (coreauth.IsDemoAccount), which is refused. A procedure with NO
// registry entry fails CLOSED (CodeInternal): the reflection contract test
// keeps the registry complete, so an unregistered procedure is a wiring bug:
// it must never reach a handler authenticated-but-not-authorized just because
// the service-level startup check sees its service mounted.
//
// There is no per-handler authorization: handlers assume the request reaching
// them is already authorized. Because TestPermissionRegistryCoversAllProcedures
// pins the registry to exactly the served procedures, a new role-gated RPC is
// enforced the moment its registry entry is added (it cannot ship unguarded),
// and the interceptor tests catch a drifted (resource, action, orgSource).
//
// It runs as a Connect interceptor, i.e. AFTER the authn middleware has populated
// the Principal in context, so the principal is always available here.
func AuthzInterceptor(authorizer *authz.Authorizer, lookup memberRoleLookup) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			spec, ok := permissionRegistry[req.Spec().Procedure]
			if !ok {
				// Fail closed. The reflection contract (TestPermissionRegistry-
				// CoversAllProcedures) pins the registry to exactly the served
				// procedures, so a miss means a procedure shipped without an authz
				// decision: a wiring bug, never a normal call. Deny it (and surface
				// it loudly) rather than serve it with authentication but no
				// authorization; this is the runtime backstop to the service-level
				// startup check, which a new procedure on a mounted service slips past.
				slog.ErrorContext(ctx, "authz: served procedure missing from permission registry; denying",
					slog.String("procedure", req.Spec().Procedure))
				err := connect.NewError(connect.CodeInternal, errors.New("internal error"))
				telemetry.RecordError(ctx, err)
				return nil, err
			}
			if !spec.IsRoleGated() {
				if spec.IsSelfWrite() {
					if err := authorizeSelfWrite(ctx, req); err != nil {
						return nil, err
					}
				}
				return next(ctx, req)
			}
			if err := authorizeRoleGated(ctx, authorizer, lookup, req, spec); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

// firstApprovalWrite is the one change the first consent page asked for: it said an
// app could read, and create and edit dashboards, and couldn't change anything else.
// Its connections keep to what it said, so nothing is ever added here: a change pug
// lets apps make later needs an approval with full access.
const firstApprovalWrite = "/shared.dashboards.v1.DashboardsService/Upsert"

// checkApproval refuses an app connected over MCP a change that its person's approval
// didn't cover. Any other caller has no approval to check.
func checkApproval(p *Principal, req connect.AnyRequest) error {
	if p.AuthType != AuthTypeMCPToken || p.FullAccess || req.Spec().Procedure == firstApprovalWrite {
		return nil
	}
	// An assistant reads this and passes it on.
	return apperr.PermissionDenied(apperr.ReasonMCPApprovalOutdated,
		"This connection was approved before Pug let apps do this. Ask the person to disconnect Pug in this app and connect it again.")
}

// authorizeSelfWrite decides a self-service write, which needs no role. A demo account
// gets none, keyed on the account rather than the session, so every session for one is
// caught, however it was minted. A caller who isn't signed in is the handler's to refuse.
func authorizeSelfWrite(ctx context.Context, req connect.AnyRequest) error {
	p, err := MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil
	}
	if coreauth.IsDemoAccount(p.Customer.Email) {
		return apperr.PermissionDenied(apperr.ReasonOrgRoleForbidden, "the demo account is read-only")
	}
	return checkApproval(p, req)
}

// authorizeRoleGated enforces one role-gated entry. JWT-only entries require a
// customer principal authenticated with a dashboard JWT, and person-only ones
// any customer principal. For other project entries, a project key already
// establishes the caller's scope. Customer principals are checked for org
// membership and the specified permission, and then, on a change, for the approval
// of the app they connected.
func authorizeRoleGated(
	ctx context.Context,
	authorizer *authz.Authorizer,
	lookup memberRoleLookup,
	req connect.AnyRequest,
	spec authzspec.Spec,
) error {
	principal, err := getPrincipalFromContext(ctx)
	if err != nil {
		return apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
	}
	if spec.IsJWTOnly() && (principal.AuthType != AuthTypeJWT || principal.Customer == nil) {
		return apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
	}
	// Project API keys establish scope when a project already resolved. Every
	// org-control RPC requires a customer for its role check.
	if principal.Customer == nil {
		if spec.IsPersonOnly() {
			// An assistant on a private key reads this and passes it on.
			return apperr.PermissionDenied(apperr.ReasonPersonRequired,
				"This connection uses a private key, which can read this but not change it, because the change would be "+
					"recorded under a person's name. Connect by signing in to Pug instead.")
		}
		if spec.OrgSource() == authzspec.OrgFromProject && principal.Project != nil {
			return nil
		}
		return apperr.PermissionDenied(apperr.ReasonOrgNotAMember, "not a member of this org")
	}

	orgID, err := resolveOrgID(req, principal, spec.OrgSource())
	if err != nil {
		return err
	}

	if _, err := requirePermission(ctx, authorizer, lookup, orgID, spec.Resource(), spec.Action()); err != nil {
		return err
	}
	// After the role, since connecting the app again wouldn't help a viewer.
	if spec.Action() != authz.ActionRead {
		if err := checkApproval(principal, req); err != nil {
			return err
		}
	}
	// Only once authorized, so a log never names an org the caller was refused.
	if spec.OrgSource() == authzspec.OrgFromMessage {
		telemetry.SetTenant(ctx, orgID, "")
	}
	return nil
}

// resolveOrgID returns the org a role-gated RPC is authorized in, per its
// orgSource: the x-project-id project's org, or the request message's org_id.
func resolveOrgID(req connect.AnyRequest, principal *Principal, src authzspec.OrgSource) (string, error) {
	switch src {
	case authzspec.OrgFromProject:
		// A customer principal without a project cannot be authorized for a
		// project-scoped RPC; mirror MustGetPrincipalWithProject's Unauthenticated.
		if principal.Project == nil {
			// A model reads this, and a /mcp tool call names its project in project_id.
			if principal.AuthType == AuthTypeMCPToken {
				return "", apperr.Unauthenticated(apperr.ReasonUnauthenticated,
					"project_id is required: list_projects names the projects you can read")
			}
			return "", apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
		}
		return principal.Project.OrgID, nil
	case authzspec.OrgFromMessage:
		// Every org-control request message carries org_id (the generated
		// GetOrgId accessor). A registry entry pointing orgFromMessage at a message
		// without it is a wiring bug surfaced as Internal and caught by the tests.
		m, ok := req.Any().(interface{ GetOrgId() string })
		if !ok {
			return "", connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		return m.GetOrgId(), nil
	default:
		return "", connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
