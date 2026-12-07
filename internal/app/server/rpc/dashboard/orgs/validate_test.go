package orgs_test

import (
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
)

func TestInviteMemberRequest_EmailRequired(t *testing.T) {
	req := orgsv1.InviteMemberRequest_builder{
		// email intentionally omitted
		OrgId: proto.String("org-1"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing email, got nil")
	}
}

func TestInviteMemberRequest_Valid(t *testing.T) {
	req := orgsv1.InviteMemberRequest_builder{
		Email: proto.String("test@example.com"),
		OrgId: proto.String("org-1"),
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("expected valid, got error: %v", err)
	}
}

func TestInviteMemberRequest_ValidWithRole(t *testing.T) {
	req := orgsv1.InviteMemberRequest_builder{
		Email: proto.String("test@example.com"),
		OrgId: proto.String("org-1"),
		Role:  orgsv1.OrgRole_ORG_ROLE_ADMIN.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("expected valid, got error: %v", err)
	}
}

// CreateRequest: display_name has required + min_len=1 + max_len=150.
// Edition 2023 "required" only checks wire presence, so an explicit min_len=1
// is needed to reject the empty string — pinning that rule keeps a future
// removal of min_len from silently regressing empty-name acceptance.

func TestCreateRequest_DisplayNameRequired(t *testing.T) {
	req := &orgsv1.CreateRequest{}
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing display_name, got nil")
	}
}

func TestCreateRequest_DisplayNameRejectsEmpty(t *testing.T) {
	req := orgsv1.CreateRequest_builder{DisplayName: proto.String("")}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for empty display_name, got nil")
	}
}

func TestCreateRequest_Valid(t *testing.T) {
	req := orgsv1.CreateRequest_builder{DisplayName: proto.String("acme")}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("expected valid, got error: %v", err)
	}
}

// An explicit "" is validated, unlike an omitted field, and must pass because it means UTC.
func TestCreateRequest_ReportingTimezone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		zone  *string
		valid bool
	}{
		{"omitted", nil, true},
		{"empty", proto.String(""), true},
		{"region", proto.String("Asia/Kolkata"), true},
		{"plus and digits", proto.String("Etc/GMT+5"), true},
		{"underscore", proto.String("America/Argentina/Buenos_Aires"), true},
		{"hyphen", proto.String("America/Port-au-Prince"), true},
		{"64 chars", proto.String(strings.Repeat("a", 64)), true},
		{"65 chars", proto.String(strings.Repeat("a", 65)), false},
		{"offset", proto.String("+00:00"), false},
		{"space", proto.String("America/New York"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := protovalidate.Validate(orgsv1.CreateRequest_builder{
				DisplayName:       proto.String("acme"),
				ReportingTimezone: tc.zone,
			}.Build())
			if (err == nil) != tc.valid {
				t.Errorf("valid = %v, want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}

// UpdateDisplayNameRequest: same display_name rules as CreateRequest; pinning
// min_len here too because edition 2023 "required" alone would accept "".

func TestUpdateDisplayNameRequest_DisplayNameRejectsEmpty(t *testing.T) {
	req := orgsv1.UpdateDisplayNameRequest_builder{
		OrgId:       proto.String("org-1"),
		DisplayName: proto.String(""),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for empty display_name, got nil")
	}
}

// LeaveRequest: org_id required.

func TestLeaveRequest_OrgIDRequired(t *testing.T) {
	req := &orgsv1.LeaveRequest{}
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing org_id, got nil")
	}
}

func TestLeaveRequest_Valid(t *testing.T) {
	req := orgsv1.LeaveRequest_builder{OrgId: proto.String("org-1")}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("expected valid, got error: %v", err)
	}
}

// UpdateMemberRoleRequest: org_id/customer_id required, role enum required +
// defined_only + not_in:[0]. The "not_in" rule rejects UNSPECIFIED; the
// defined_only rejects unknown enum values.

func TestUpdateMemberRoleRequest_OrgIDRequired(t *testing.T) {
	req := orgsv1.UpdateMemberRoleRequest_builder{
		CustomerId: proto.String("cust-1"),
		Role:       orgsv1.OrgRole_ORG_ROLE_ADMIN.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing org_id, got nil")
	}
}

func TestUpdateMemberRoleRequest_CustomerIDRequired(t *testing.T) {
	req := orgsv1.UpdateMemberRoleRequest_builder{
		OrgId: proto.String("org-1"),
		Role:  orgsv1.OrgRole_ORG_ROLE_ADMIN.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing customer_id, got nil")
	}
}

func TestUpdateMemberRoleRequest_RoleRejectsUnspecified(t *testing.T) {
	req := orgsv1.UpdateMemberRoleRequest_builder{
		OrgId:      proto.String("org-1"),
		CustomerId: proto.String("cust-1"),
		Role:       orgsv1.OrgRole_ORG_ROLE_UNSPECIFIED.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for UNSPECIFIED role, got nil")
	}
}

func TestUpdateMemberRoleRequest_Valid(t *testing.T) {
	req := orgsv1.UpdateMemberRoleRequest_builder{
		OrgId:      proto.String("org-1"),
		CustomerId: proto.String("cust-1"),
		Role:       orgsv1.OrgRole_ORG_ROLE_ADMIN.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("expected valid, got error: %v", err)
	}
}

// ResendInviteRequest: org_id + invitation_id both required.

func TestResendInviteRequest_InvitationIDRequired(t *testing.T) {
	req := orgsv1.ResendInviteRequest_builder{
		OrgId: proto.String("org-1"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing invitation_id, got nil")
	}
}

// An allow-list, so a role added to OrgRole later can't become an auto-join role.
func TestSetDomainSettingsRequest_AutoJoinRoles(t *testing.T) {
	for v := range orgsv1.OrgRole_name {
		role := orgsv1.OrgRole(v)
		req := orgsv1.SetDomainSettingsRequest_builder{
			OrgId:                proto.String("org-1"),
			AutoJoinRole:         role.Enum(),
			MembersCanCreateOrgs: proto.Bool(true),
		}.Build()
		allowed := role == orgsv1.OrgRole_ORG_ROLE_UNSPECIFIED || role == orgsv1.OrgRole_ORG_ROLE_MEMBER || role == orgsv1.OrgRole_ORG_ROLE_VIEWER
		if err := protovalidate.Validate(req); (err == nil) != allowed {
			t.Errorf("%s: err = %v, want allowed = %v", role, err, allowed)
		}
	}
}

func TestSetDomainSettingsRequest_MembersCanCreateOrgsRequired(t *testing.T) {
	req := orgsv1.SetDomainSettingsRequest_builder{OrgId: proto.String("org-1")}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing members_can_create_orgs, got nil")
	}
}

// An omitted require_sso must not read as false and silently turn Require SSO off.
func TestUpdateDomainRequest_RequireSSORequired(t *testing.T) {
	req := orgsv1.UpdateDomainRequest_builder{OrgId: proto.String("org-1"), DomainId: proto.String("d-1")}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Error("expected validation error for missing require_sso, got nil")
	}
	req.SetRequireSso(false)
	if err := protovalidate.Validate(req); err != nil {
		t.Errorf("explicit false: %v", err)
	}
}
