package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pug-sh/pug/internal/core/affiliates"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreoauth "github.com/pug-sh/pug/internal/core/auth/oauth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func countReferrals(t *testing.T, db *testutil.TestPostgres) int {
	t.Helper()
	var n int
	if err := db.PgW.QueryRow(t.Context(), `select count(*) from affiliate_referrals`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSignUpStoresTheReferralOnlyOnTheDefaultOrgItCreates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := context.Background()
	read := dbread.New(db.PgW)
	pub := &stubPublisher{}
	svc := mustNewTestAuthService(t, db, pub)

	if err := svc.RequestMagicLink(ctx, "referred@example.com", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompleteMagicLink(ctx, lastMagicToken(t, pub), "", "ref-new"); err != nil {
		t.Fatal(err)
	}
	cust, err := read.GetCustomerByEmail(ctx, "referred@example.com")
	if err != nil {
		t.Fatal(err)
	}
	orgs, err := read.GetOrgsByCustomerID(ctx, cust.ID)
	if err != nil || len(orgs) != 1 {
		t.Fatalf("orgs = %d, %v", len(orgs), err)
	}
	ref, err := read.GetAffiliateReferralByOrgID(ctx, orgs[0].ID)
	if err != nil {
		t.Fatalf("GetAffiliateReferralByOrgID: %v", err)
	}
	if ref.ReferralID != "ref-new" || ref.Source != affiliates.SourceSignup || ref.CustomerID.String != cust.ID {
		t.Errorf("referral = %+v", ref)
	}

	// An account whose org has no referral, so on conflict cannot hide a store.
	for _, referral := range []string{"", "ref-later"} {
		if err := svc.RequestMagicLink(ctx, "plain@example.com", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CompleteMagicLink(ctx, lastMagicToken(t, pub), "", referral); err != nil {
			t.Fatal(err)
		}
	}
	if n := countReferrals(t, db); n != 1 {
		t.Errorf("an existing account's sign-in stored a referral: %d rows", n)
	}

	write := dbwrite.New(db.PgW)
	org, err := write.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: "org-aff-invite", DisplayName: "Invite Org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := write.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: org.ID, CustomerID: cust.ID, Role: coreorgs.RoleAdmin.String()}); err != nil {
		t.Fatal(err)
	}
	dispatch, err := coreorgs.NewService(db.PgRO, db.PgW, &stubPublisher{}).InviteMemberWithRole(ctx, org.ID, cust.ID, "invitee@example.com", coreorgs.RoleMember, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompleteMagicLink(ctx, dispatch.RawToken, "", "ref-invite"); err != nil {
		t.Fatal(err)
	}
	if _, err := read.GetAffiliateReferralByOrgID(ctx, org.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("joining by invite labeled the org: %v", err)
	}
	if n := countReferrals(t, db); n != 1 {
		t.Errorf("an invite stored a referral: %d rows", n)
	}
}

func TestOIDCSignUpStoresTheReferral(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := context.Background()
	registry := coreoauth.NewRegistry(mockOAuthProvider{identity: mustVerifiedIdentity(t, coreoauth.Claims{
		Subject: "oidc-sub-referred", Email: "oidc-referred@example.com", EmailVerified: true,
	})})
	svc := coreauth.NewServiceWithOAuthForTest(ctx, db.PgRO, db.PgW, []byte("test-secret-key-for-jwt"), &stubPublisher{}, coreoauth.TestConfig("client-id"), registry)

	if _, err := svc.CompleteOIDCSignIn(ctx, testOIDCProvider, coreoauth.AuthorizationCode{Code: "code"}, "", "", "ref-oidc"); err != nil {
		t.Fatal(err)
	}
	read := dbread.New(db.PgW)
	cust, err := read.GetCustomerByEmail(ctx, "oidc-referred@example.com")
	if err != nil {
		t.Fatal(err)
	}
	orgs, err := read.GetOrgsByCustomerID(ctx, cust.ID)
	if err != nil || len(orgs) != 1 {
		t.Fatalf("orgs = %d, %v", len(orgs), err)
	}
	if ref, err := read.GetAffiliateReferralByOrgID(ctx, orgs[0].ID); err != nil || ref.ReferralID != "ref-oidc" {
		t.Errorf("referral = %+v, %v", ref, err)
	}
}
