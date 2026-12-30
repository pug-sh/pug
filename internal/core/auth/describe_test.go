package auth_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/rs/xid"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

func TestDescribeMagicLink_SignInLink(t *testing.T) {
	f := newSSOFixture(t)
	pub := &stubPublisher{}
	svc := mustNewTestAuthService(t, f.db, pub)
	if err := svc.RequestMagicLink(f.ctx, "dana@example.com", ""); err != nil {
		t.Fatalf("RequestMagicLink: %v", err)
	}
	token := lastMagicToken(t, pub)

	for range 2 {
		got, err := svc.DescribeMagicLink(f.ctx, token)
		if want := (coreauth.MagicLink{Email: "dana@example.com"}); err != nil || got != want {
			t.Fatalf("DescribeMagicLink = %+v, %v; want %+v", got, err, want)
		}
	}
	if _, err := svc.CompleteMagicLink(f.ctx, token, "", ""); err != nil {
		t.Fatalf("CompleteMagicLink after two looks: %v", err)
	}
}

func TestDescribeMagicLink_Invite(t *testing.T) {
	f := newSSOFixture(t)
	w := dbwrite.New(f.db.PgW)
	svc := mustNewTestAuthService(t, f.db, &stubPublisher{})
	for _, tt := range []struct {
		name         string
		orgName      string
		inviterName  string
		unproved     bool
		gone         bool
		wantName     string
		wantNoSender bool
	}{
		{name: "a sender with a name", orgName: "Acme", inviterName: "Nina Berg", wantName: "Nina Berg"},
		{name: "a sender without a name", orgName: "Acme"},
		{name: "a sender who never proved their address", orgName: "Acme", inviterName: "Nina Berg", unproved: true, wantNoSender: true},
		{name: "a sender whose account is gone", orgName: "Acme", inviterName: "Nina Berg", gone: true, wantNoSender: true},
		{name: "names as long and as odd as they may be", orgName: "Acme\n\u202e" + strings.Repeat("Ä", 144),
			inviterName: "Nina\n\u202eBerg", wantName: "Nina\n\u202eBerg"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inviterID := xid.New().String()
			inviterEmail := inviterID + "@example.com"
			if _, err := w.CreateCustomer(f.ctx, dbwrite.CreateCustomerParams{ID: inviterID, Email: inviterEmail, DisplayName: tt.inviterName}); err != nil {
				t.Fatalf("CreateCustomer: %v", err)
			}
			if !tt.unproved {
				if _, err := w.MarkCustomerEmailVerified(f.ctx, inviterID); err != nil {
					t.Fatalf("MarkCustomerEmailVerified: %v", err)
				}
			}
			org, err := f.orgs.CreateOrgWithDefaults(f.ctx, inviterID, tt.orgName, "")
			if err != nil {
				t.Fatalf("CreateOrgWithDefaults: %v", err)
			}
			dispatch, err := f.orgs.InviteMemberWithRole(f.ctx, org.ID, inviterID, "dana@example.com", coreorgs.RoleMember, "")
			if err != nil {
				t.Fatalf("InviteMemberWithRole: %v", err)
			}
			if tt.gone {
				if _, err := f.db.PgW.Exec(f.ctx, "delete from customers where id = $1", inviterID); err != nil {
					t.Fatalf("delete the sender: %v", err)
				}
			}

			want := coreorgs.Invite{OrgID: org.ID, OrgDisplayName: tt.orgName, InviterDisplayName: tt.wantName, InviterEmail: inviterEmail}
			if tt.wantNoSender {
				want.InviterEmail = ""
			}
			for range 2 {
				got, err := svc.DescribeMagicLink(f.ctx, dispatch.RawToken)
				if err != nil || got.Email != "dana@example.com" || got.Invite == nil || *got.Invite != want {
					t.Fatalf("DescribeMagicLink = %+v (invite %+v), %v; want dana@example.com and %+v", got, got.Invite, err, want)
				}
			}
			session, err := svc.CompleteMagicLink(f.ctx, dispatch.RawToken, "", "")
			if err != nil || !slices.Equal(session.JoinedOrgIDs, []string{org.ID}) {
				t.Fatalf("CompleteMagicLink after two looks = joined %v, %v; want %s", session.JoinedOrgIDs, err, org.ID)
			}
		})
	}
}

// Using the link says that a domain requires SSO, looking at it doesn't.
func TestDescribeMagicLink_DomainRequiresSSO(t *testing.T) {
	f := newSSOFixture(t)
	pub := &stubPublisher{}
	svc := mustNewTestAuthService(t, f.db, pub)
	orgID := f.org("acme.com", coreorgs.DomainSettings{MembersCanCreateOrgs: true})
	admins, err := f.read.GetOrgMembersByOrgID(f.ctx, orgID)
	if err != nil || len(admins) != 1 {
		t.Fatalf("admins = %v, %v", admins, err)
	}
	invite, err := f.orgs.InviteMemberWithRole(f.ctx, orgID, admins[0].CustomerID, "dana@acme.com", coreorgs.RoleMember, "")
	if err != nil {
		t.Fatalf("InviteMemberWithRole: %v", err)
	}
	if err := svc.RequestMagicLink(f.ctx, "bob@acme.com", ""); err != nil {
		t.Fatalf("RequestMagicLink: %v", err)
	}
	f.requireSSO(orgID, "acme.com", true)

	for _, link := range []struct {
		token, email string
		invite       bool
	}{
		{lastMagicToken(t, pub), "bob@acme.com", false},
		{invite.RawToken, "dana@acme.com", true},
	} {
		got, err := svc.DescribeMagicLink(f.ctx, link.token)
		if err != nil || got.Email != link.email || (got.Invite != nil) != link.invite {
			t.Errorf("DescribeMagicLink = %+v, %v; want %s", got, err, link.email)
		}
		_, err = svc.CompleteMagicLink(f.ctx, link.token, "", "")
		wantSSORequired(t, err, "acme.com", link.invite)
	}
}
