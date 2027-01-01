// Package authz centralizes pug's role-based authorization policy.
//
// It holds the role-to-permission matrix and the role hierarchy as an in-memory
// Casbin enforcer. Role ASSIGNMENT (who has which role in which org) stays in
// Postgres (org_members) and is resolved fresh per request by the caller, who
// passes the resolved role into Authorize. Casbin therefore answers only one
// question: "may this role perform this action on this resource?" There is no
// sync between Casbin and the DB, and no distributed cache invalidation to get wrong.
//
// The model and policy are plain Go (no .conf / .csv / go:embed): both are
// reviewed like code and change only on deploy.
package authz

// Resource identifies a protected resource type: the Casbin object. A resource
// is declared here only when a real served RPC needs it; speculative/roadmap
// resources are intentionally absent (add them when the feature actually lands).
type Resource string

// Action identifies an operation on a resource: the Casbin action.
//
// Today the only actions are the four CRUD verbs, granted in bulk by the "manage"
// authoring helper (see policy.go). Any future non-CRUD action (e.g. erase for
// GDPR/DPDP, export, send) must be added here and granted explicitly, never
// folded into manage, so "manage X" can never silently confer it.
type Action string

const (
	// Org-scoped resources, each gating on its own resource. project's Create
	// additionally gates race-safe in SQL.
	ResourceOrg        Resource = "org"
	ResourceMember     Resource = "member"
	ResourceInvitation Resource = "invitation"
	ResourceProject    Resource = "project"
	// ResourceDomain is an org's domains and domain settings. Admin-only, reads included.
	ResourceDomain Resource = "domain"

	// ResourceUsage is an org's metered event counts. Read-only and on the viewer
	// floor: it spans every project the org owns, and the person who notices a
	// spike is rarely the admin. The meter writes it, no RPC does.
	ResourceUsage Resource = "usage"

	// ResourceBilling is an org's entitlement (its plan, allowance and period) and the
	// checkout and portal sessions that buy one. Reads are on the viewer floor beside
	// ResourceUsage; create is admin-only and mints a session, never an entitlement.
	ResourceBilling Resource = "billing"

	// ResourceAPIKey is a project's API keys, so its org resolves from the
	// x-project-id project like the project-data resources below. Minting a
	// credential for a whole project is an administrative act, so create/delete sit
	// with admin while every role reads. There is deliberately no update action:
	// a key is created and revoked, never edited.
	ResourceAPIKey Resource = "api_key"
	// ResourceEndpoint is where a project's events come in besides pug's own address. An entry decides whether pug believes
	// what a proxy says about the visitor, so only admins write, as with the keys above. An address is never edited: update is
	// a call of pug's to the endpoint, which stores what it finds.
	ResourceEndpoint Resource = "endpoint"
	// ResourceAppClaim is a project's store app claims. Org admins manage and read them.
	ResourceAppClaim Resource = "app_claim"

	// Project-data resources, their org resolved from the x-project-id project.
	// viewer holds read on each, member full CRUD. The API-key path is a deliberate
	// no-op (coarse project scope).
	ResourceAnnotation Resource = "annotation"
	ResourceAudience   Resource = "audience"
	ResourceDashboard  Resource = "dashboard"
	ResourceGoal       Resource = "goal"
	ResourceIdea       Resource = "idea"
	ResourceInsight    Resource = "insight"
	// ResourceInsightShare is a project's links to single charts, which open without an account.
	ResourceInsightShare Resource = "insight_share"
	ResourceActivity     Resource = "activity"
	ResourceProfile      Resource = "profile"
	ResourceSavedEvent   Resource = "saved_event"

	// ResourceTrackingHealth is a project's tracking checks, its org resolved from
	// the x-project-id project. They only read what the project's events carry, so
	// every role reads and there is nothing to write.
	ResourceTrackingHealth Resource = "tracking_health"
)

const (
	ActionCreate Action = "create"
	ActionRead   Action = "read"
	ActionUpdate Action = "update"
	ActionDelete Action = "delete"
)

// allResources and allActions are the declared taxonomy the policy tests iterate.
// Every declared resource must be granted to at least one role: an ungranted one
// would make every check against it fail closed but SILENTLY, since Casbin simply
// never matches. Keep these in sync when adding a const.
var allResources = []Resource{
	ResourceOrg, ResourceMember, ResourceInvitation,
	ResourceProject, ResourceDomain, ResourceUsage, ResourceBilling, ResourceAPIKey, ResourceEndpoint,
	ResourceAppClaim, ResourceAnnotation, ResourceAudience, ResourceDashboard, ResourceGoal, ResourceIdea, ResourceInsight, ResourceInsightShare, ResourceActivity, ResourceProfile,
	ResourceSavedEvent,
	ResourceTrackingHealth,
}

var allActions = []Action{ActionCreate, ActionRead, ActionUpdate, ActionDelete}
