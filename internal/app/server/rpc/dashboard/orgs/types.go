package orgs

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// roleFromProto translates a proto OrgRole enum into the service-layer Role.
// Returns ok=false for UNSPECIFIED or any enum value not in the recognized
// set; callers MUST reject the request explicitly rather than passing the
// zero-value Role onward. Protovalidate's not_in:[0] / defined_only catches
// most of this at the interceptor, but the second check here keeps the
// type-level invariant load-bearing even if validation is bypassed.
func roleFromProto(p orgsv1.OrgRole) (coreorgs.Role, bool) {
	switch p {
	case orgsv1.OrgRole_ORG_ROLE_ADMIN:
		return coreorgs.RoleAdmin, true
	case orgsv1.OrgRole_ORG_ROLE_MEMBER:
		return coreorgs.RoleMember, true
	case orgsv1.OrgRole_ORG_ROLE_VIEWER:
		return coreorgs.RoleViewer, true
	default:
		return "", false
	}
}

func inviteRoleFromProto(p orgsv1.OrgRole) (coreorgs.Role, bool) {
	if p == orgsv1.OrgRole_ORG_ROLE_UNSPECIFIED {
		return coreorgs.RoleMember, true
	}
	return roleFromProto(p)
}

// roleFromDBJoinRow parses a raw role string from a DB-join row (where the
// role column is selected as plain text rather than going through
// Service.GetMemberRole's typed parse). On unknown values, logs a WarnContext
// and returns the empty Role so toRPCRole maps it to UNSPECIFIED on the wire.
// Read-path drift is soft-failed (rather than hard-failed) because List/Get
// are user-facing reads where surfacing a server-side error would block the
// dashboard; the WarnContext + UNSPECIFIED combo is the operator signal.
func roleFromDBJoinRow(ctx context.Context, raw string) coreorgs.Role {
	role, err := coreorgs.ParseRole(raw)
	if err != nil {
		slog.WarnContext(ctx, "unknown org role from database, falling back to UNSPECIFIED", slog.String("role", raw))
		return ""
	}
	return role
}

func toRPCOrgFromWrite(o dbwrite.Org, role coreorgs.Role) *orgsv1.Org {
	return orgsv1.Org_builder{
		DisplayName: proto.String(o.DisplayName),
		Id:          proto.String(o.ID),
		Role:        toRPCRole(role).Enum(),
	}.Build()
}

// toRPCOrgWithRole converts the joined read-row (which already carries the
// caller's role) into the proto Org. The role is parsed at this boundary so
// drift surfaces as UNSPECIFIED on the wire with an operator-visible log.
func toRPCOrgWithRole(ctx context.Context, row dbread.GetOrgWithRoleByIDAndCustomerIDRow) *orgsv1.Org {
	return orgsv1.Org_builder{
		DisplayName: proto.String(row.DisplayName),
		Id:          proto.String(row.ID),
		Role:        toRPCRole(roleFromDBJoinRow(ctx, row.Role)).Enum(),
	}.Build()
}

// toRPCRole maps a coreorgs.Role to its proto enum equivalent. Anything else,
// such as the empty Role roleFromDBJoinRow returns on drift, maps to UNSPECIFIED.
func toRPCRole(role coreorgs.Role) orgsv1.OrgRole {
	switch role {
	case coreorgs.RoleAdmin:
		return orgsv1.OrgRole_ORG_ROLE_ADMIN
	case coreorgs.RoleMember:
		return orgsv1.OrgRole_ORG_ROLE_MEMBER
	case coreorgs.RoleViewer:
		return orgsv1.OrgRole_ORG_ROLE_VIEWER
	default:
		return orgsv1.OrgRole_ORG_ROLE_UNSPECIFIED
	}
}

func toRPCInvitationStatus(ctx context.Context, status string) orgsv1.InvitationStatus {
	if v, ok := orgsv1.InvitationStatus_value[status]; ok {
		return orgsv1.InvitationStatus(v)
	}
	slog.WarnContext(ctx, "unknown invitation status from database, falling back to UNSPECIFIED", slog.String("status", status))
	return orgsv1.InvitationStatus_INVITATION_STATUS_UNSPECIFIED
}

// toRPCInvitation and toRPCInvitationRO must be kept in sync — they convert
// the write and read invitation models to the same proto message. The proto
// OrgInvitation has no token field; invite acceptance is driven by the emailed
// link, never by a value returned from these endpoints.
func toRPCInvitation(ctx context.Context, inv dbwrite.OrgInvitation) *orgsv1.OrgInvitation {
	var expiresAt string
	if inv.ExpiresAt.Valid {
		expiresAt = inv.ExpiresAt.Time.UTC().Format("2006-01-02T15:04:05Z")
	}
	return orgsv1.OrgInvitation_builder{
		Email:     proto.String(inv.Email),
		ExpiresAt: proto.String(expiresAt),
		Id:        proto.String(inv.ID),
		OrgId:     proto.String(inv.OrgID),
		Status:    toRPCInvitationStatus(ctx, inv.Status).Enum(),
		Role:      toRPCRole(roleFromDBJoinRow(ctx, inv.Role)).Enum(),
	}.Build()
}

func toRPCInvitationRO(ctx context.Context, inv dbread.OrgInvitation) *orgsv1.OrgInvitation {
	var expiresAt string
	if inv.ExpiresAt.Valid {
		expiresAt = inv.ExpiresAt.Time.UTC().Format("2006-01-02T15:04:05Z")
	}
	return orgsv1.OrgInvitation_builder{
		Email:     proto.String(inv.Email),
		ExpiresAt: proto.String(expiresAt),
		Id:        proto.String(inv.ID),
		OrgId:     proto.String(inv.OrgID),
		Status:    toRPCInvitationStatus(ctx, inv.Status).Enum(),
		Role:      toRPCRole(roleFromDBJoinRow(ctx, inv.Role)).Enum(),
	}.Build()
}

func optionalString(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return proto.String(t.String)
}

func toRPCDomainSettings(s coreorgs.DomainSettings) *orgsv1.DomainSettings {
	return orgsv1.DomainSettings_builder{
		AutoJoinRole:         toRPCRole(s.AutoJoinRole).Enum(),
		MembersCanCreateOrgs: proto.Bool(s.MembersCanCreateOrgs),
	}.Build()
}

func toRPCDomain(d coreorgs.Domain) *orgsv1.OrgDomain {
	status := orgsv1.DomainStatus_DOMAIN_STATUS_PENDING
	var verifiedAt string
	if d.Verified() {
		status = orgsv1.DomainStatus_DOMAIN_STATUS_VERIFIED
		verifiedAt = d.VerifiedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	method := orgsv1.DomainVerificationMethod_DOMAIN_VERIFICATION_METHOD_UNSPECIFIED
	switch d.VerificationMethod {
	case coreorgs.VerificationMethodDNS:
		method = orgsv1.DomainVerificationMethod_DOMAIN_VERIFICATION_METHOD_DNS
	case coreorgs.VerificationMethodOperator:
		method = orgsv1.DomainVerificationMethod_DOMAIN_VERIFICATION_METHOD_OPERATOR
	}
	return orgsv1.OrgDomain_builder{
		Id:                             proto.String(d.ID),
		Domain:                         proto.String(d.Domain),
		Status:                         status.Enum(),
		VerificationMethod:             method.Enum(),
		TxtRecordName:                  proto.String(d.TXTRecordName()),
		TxtRecordValue:                 proto.String(d.TXTRecordValue()),
		VerifiedAt:                     proto.String(verifiedAt),
		OrgCreationRestrictedElsewhere: proto.Bool(d.OrgCreationRestrictedElsewhere),
		RequireSso:                     proto.Bool(d.RequireSSO),
		SsoSeen:                        proto.Bool(d.SSOSeen),
		SsoRequiredElsewhere:           proto.Bool(d.SSORequiredElsewhere),
		SsoConnectionId:                proto.String(d.SSOConnectionID),
		SsoConnectionElsewhere:         proto.Bool(d.SSOConnectionElsewhere),
	}.Build()
}

func toRPCSSOConnection(c coreorgs.SSOConnection) *orgsv1.SSOConnection {
	domains := make([]*orgsv1.SSOConnectionDomain, 0, len(c.Domains))
	for _, d := range c.Domains {
		domains = append(domains, orgsv1.SSOConnectionDomain_builder{Id: proto.String(d.ID), Domain: proto.String(d.Domain)}.Build())
	}
	return orgsv1.SSOConnection_builder{
		Id:        proto.String(c.ID),
		Label:     proto.String(c.Label),
		IssuerUrl: proto.String(c.IssuerURL),
		ClientId:  proto.String(c.ClientID),
		Domains:   domains,
	}.Build()
}
