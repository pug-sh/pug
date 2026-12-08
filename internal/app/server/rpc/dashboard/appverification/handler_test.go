package appverification_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	appverificationrpc "github.com/pug-sh/pug/internal/app/server/rpc/dashboard/appverification"
	"github.com/pug-sh/pug/internal/core/appverification"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	appverificationv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/appverification/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/appverification/v1/appverificationv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestAppClaimLifecycle(t *testing.T) {
	f := newDashboard(t)
	ctx := t.Context()
	googleID := "com.example.catalog"
	createGoogle := func(app string) *appverificationv1.AppClaim {
		t.Helper()
		resp, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.CreateRequest_builder{
			Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY.Enum(),
			AppIdOrUrl: proto.String(app),
		}.Build()))
		if err != nil {
			t.Fatalf("Create(%q): %v", app, err)
		}
		return resp.Msg.GetClaim()
	}

	first := createGoogle("https://play.google.com/store/apps/details?id=" + googleID)
	if first.GetAppId() != googleID || first.GetProjectId() != f.projectID {
		t.Errorf("Create = app %q in project %q, want %q in %q", first.GetAppId(), first.GetProjectId(), googleID, f.projectID)
	}
	if first.GetState() != appverificationv1.ClaimState_CLAIM_STATE_PENDING_VERIFIER {
		t.Errorf("new claim state = %v, want CLAIM_STATE_PENDING_VERIFIER", first.GetState())
	}
	if first.GetStoreInvitation() != nil || first.GetVerifyTime() != nil {
		t.Errorf("new claim has invitation %v and verify time %v, want neither", first.GetStoreInvitation(), first.GetVerifyTime())
	}
	wantExpiry := first.GetCreateTime().AsTime().Add(7 * 24 * time.Hour)
	if gotExpiry := first.GetExpireTime().AsTime(); gotExpiry.Sub(wantExpiry).Abs() > time.Second {
		t.Errorf("expire_time = %v, want %v", gotExpiry, wantExpiry)
	}
	if again := createGoogle(googleID); again.GetId() != first.GetId() {
		t.Fatalf("Create of the same app = claim %s, want the pending claim %s", again.GetId(), first.GetId())
	}

	const inviteEmail = "test-verifier@pug-verifiers.iam.gserviceaccount.com"
	const verifierID = "100000000000000000000"
	_, err := f.service.Assign(ctx, f.projectID, first.GetId(), "operator", inviteEmail, verifierID)
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	id := proto.String(first.GetId())
	get, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.GetRequest_builder{ClaimId: id}.Build()))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	awaiting := get.Msg.GetClaim()
	if awaiting.GetState() != appverificationv1.ClaimState_CLAIM_STATE_AWAITING_STORE_ACCESS {
		t.Errorf("state after Assign = %v, want CLAIM_STATE_AWAITING_STORE_ACCESS", awaiting.GetState())
	}
	if got := awaiting.GetStoreInvitation().GetEmail(); got != inviteEmail {
		t.Errorf("invitation email = %q, want %q", got, inviteEmail)
	}
	if got := awaiting.GetStoreInvitation().GetInstructions(); !strings.Contains(got, "View app information (read-only)") {
		t.Errorf("Play instructions = %q, want them to name View app information (read-only)", got)
	}
	wire, err := protojson.Marshal(awaiting)
	if err != nil {
		t.Fatalf("marshal claim: %v", err)
	}
	if strings.Contains(string(wire), verifierID) {
		t.Errorf("claim on the wire = %s, want no verifier account ID", wire)
	}

	apple, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.CreateRequest_builder{
		Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_APP_STORE_CONNECT.Enum(),
		AppIdOrUrl: proto.String("https://apps.apple.com/us/app/catalog/id1234567890"),
	}.Build()))
	if err != nil {
		t.Fatalf("Create of an Apple app: %v", err)
	}
	if got := apple.Msg.GetClaim().GetAppId(); got != "1234567890" {
		t.Errorf("Apple app_id = %q, want 1234567890", got)
	}

	appleClaimID := apple.Msg.GetClaim().GetId()
	const appleInvite = "apple-verifier@example.com"
	const appleKeyID = "ABCDEF1234"
	_, err = f.service.Assign(ctx, f.projectID, appleClaimID, "operator", appleInvite, "")
	if err != nil {
		t.Fatalf("Assign of the Apple claim: %v", err)
	}
	_, err = f.service.BindAppleKey(ctx, f.projectID, appleClaimID, "operator", appleKeyID)
	if err != nil {
		t.Fatalf("BindAppleKey: %v", err)
	}
	appleReq := appverificationv1.GetRequest_builder{ClaimId: proto.String(appleClaimID)}.Build()
	appleAwaiting, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appleReq))
	if err != nil {
		t.Fatalf("Get of the Apple claim: %v", err)
	}
	appleInvitation := appleAwaiting.Msg.GetClaim().GetStoreInvitation()
	if appleInvitation.GetEmail() != appleInvite {
		t.Errorf("Apple invitation email = %q, want %q", appleInvitation.GetEmail(), appleInvite)
	}
	if !strings.Contains(appleInvitation.GetInstructions(), "Users and Access") {
		t.Errorf("Apple instructions = %q, want them to name Users and Access", appleInvitation.GetInstructions())
	}
	wire, err = protojson.Marshal(appleAwaiting.Msg.GetClaim())
	if err != nil {
		t.Fatalf("marshal Apple claim: %v", err)
	}
	if strings.Contains(string(wire), appleKeyID) {
		t.Errorf("Apple claim on the wire = %s, want no key ID", wire)
	}

	const bundleID = "com.example.apple-catalog"
	verified, err := f.service.Verify(ctx, f.projectID, appleClaimID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return bundleID, nil
	})
	if err != nil {
		t.Fatalf("Verify of the Apple claim: %v", err)
	}
	appleVerified, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appleReq))
	if err != nil {
		t.Fatalf("Get of the verified Apple claim: %v", err)
	}
	verifiedClaim := appleVerified.Msg.GetClaim()
	if verifiedClaim.GetState() != appverificationv1.ClaimState_CLAIM_STATE_VERIFIED || verifiedClaim.GetBundleId() != bundleID {
		t.Errorf("verified Apple claim = %v with bundle %q, want CLAIM_STATE_VERIFIED with %q", verifiedClaim.GetState(), verifiedClaim.GetBundleId(), bundleID)
	}
	if got := verifiedClaim.GetVerifyTime().AsTime(); !verified.VerifiedAt.Equal(got) {
		t.Errorf("verify_time = %v, want %v", got, verified.VerifiedAt)
	}
	if verifiedClaim.GetStoreInvitation() != nil {
		t.Errorf("verified claim still has invitation %v", verifiedClaim.GetStoreInvitation())
	}

	from, err := f.client.List(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.ListRequest_builder{PageSize: proto.Int32(1)}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if claims := from.Msg.GetClaims(); len(claims) != 1 || claims[0].GetId() != apple.Msg.GetClaim().GetId() {
		t.Fatalf("first page = %v, want only the Apple claim %s", claims, apple.Msg.GetClaim().GetId())
	}
	if from.Msg.GetNextPageToken() == "" {
		t.Fatal("first page has no next_page_token")
	}
	tail, err := f.client.List(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.ListRequest_builder{
		PageSize:  proto.Int32(1),
		PageToken: proto.String(from.Msg.GetNextPageToken()),
	}.Build()))
	if err != nil {
		t.Fatalf("List of the second page: %v", err)
	}
	if claims := tail.Msg.GetClaims(); len(claims) != 1 || claims[0].GetId() != first.GetId() {
		t.Fatalf("second page = %v, want only the Play claim %s", claims, first.GetId())
	}
	if got := tail.Msg.GetNextPageToken(); got != "" {
		t.Errorf("last page next_page_token = %q, want none", got)
	}

	revoked, err := f.client.Revoke(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.RevokeRequest_builder{ClaimId: id}.Build()))
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := revoked.Msg.GetClaim().GetState(); got != appverificationv1.ClaimState_CLAIM_STATE_REVOKED {
		t.Errorf("state after Revoke = %v, want CLAIM_STATE_REVOKED", got)
	}
	if inv := revoked.Msg.GetClaim().GetStoreInvitation(); inv != nil {
		t.Errorf("revoked claim still has invitation %v", inv)
	}
	if again := createGoogle(googleID); again.GetId() == first.GetId() {
		t.Errorf("Create after Revoke returned the revoked claim %s, want a new one", first.GetId())
	}
}

func TestAppClaimsRequireOrgAdminAndStayInProject(t *testing.T) {
	f := newDashboard(t)
	ctx := t.Context()
	newClaim := appverificationv1.CreateRequest_builder{
		Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY.Enum(),
		AppIdOrUrl: proto.String("com.example.hidden"),
	}.Build()
	created, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, newClaim))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := proto.String(created.Msg.GetClaim().GetId())

	for _, tc := range []struct {
		name, jwt, projectID string
		code                 connect.Code
	}{
		{"member", f.memberJWT, f.projectID, connect.CodePermissionDenied},
		{"no project header", f.adminJWT, "", connect.CodeUnauthenticated},
		{"outside org", f.adminJWT, f.foreignProjectID, connect.CodeUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.client.List(ctx, scoped(tc.jwt, tc.projectID, &appverificationv1.ListRequest{}))
			if got := connect.CodeOf(err); got != tc.code {
				t.Errorf("List: code %v (%v), want %v", got, err, tc.code)
			}
			_, err = f.client.Revoke(ctx, scoped(tc.jwt, tc.projectID, appverificationv1.RevokeRequest_builder{ClaimId: id}.Build()))
			if got := connect.CodeOf(err); got != tc.code {
				t.Errorf("Revoke: code %v (%v), want %v", got, err, tc.code)
			}
		})
	}

	for _, apiKey := range []string{"pub_sdk-key", "prv_analytics-key"} {
		req := scoped("", f.projectID, newClaim)
		req.Header().Set(rpc.HeaderAPIKey, apiKey)
		_, err := f.client.Create(ctx, req)
		if got := connect.CodeOf(err); got != connect.CodeUnauthenticated {
			t.Errorf("Create with API key %s: code %v (%v), want %v", apiKey, got, err, connect.CodeUnauthenticated)
		}
	}

	list, err := f.client.List(ctx, scoped(f.adminJWT, f.siblingProjectID, &appverificationv1.ListRequest{}))
	if err != nil {
		t.Fatalf("List in the sibling project: %v", err)
	}
	if claims := list.Msg.GetClaims(); len(claims) != 0 {
		t.Errorf("sibling project lists %v, want no claims", claims)
	}
	_, err = f.client.Get(ctx, scoped(f.adminJWT, f.siblingProjectID, appverificationv1.GetRequest_builder{ClaimId: id}.Build()))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("Get from the sibling project: code %v (%v), want %v", got, err, connect.CodeNotFound)
	}
	_, err = f.client.Revoke(ctx, scoped(f.adminJWT, f.siblingProjectID, appverificationv1.RevokeRequest_builder{ClaimId: id}.Build()))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("Revoke from the sibling project: code %v (%v), want %v", got, err, connect.CodeNotFound)
	}

	get, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appverificationv1.GetRequest_builder{ClaimId: id}.Build()))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := get.Msg.GetClaim().GetState(); got != appverificationv1.ClaimState_CLAIM_STATE_PENDING_VERIFIER {
		t.Errorf("state after the refused calls = %v, want CLAIM_STATE_PENDING_VERIFIER", got)
	}
}

type dashboard struct {
	service          *appverification.Service
	client           appverificationv1connect.AppVerificationServiceClient
	adminJWT         string
	memberJWT        string
	projectID        string
	siblingProjectID string
	foreignProjectID string
}

func newDashboard(t *testing.T) dashboard {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Postgres integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	write := dbwrite.New(db.PgW)
	secret := []byte("test-app-claims-dashboard-key")
	createOrg := func() string {
		org, err := write.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: xid.New().String(), DisplayName: "App verification"})
		if err != nil {
			t.Fatalf("CreateOrg: %v", err)
		}
		return org.ID
	}
	createProject := func(orgID, displayName string) string {
		project, err := write.CreateProject(ctx, dbwrite.CreateProjectParams{
			ID: xid.New().String(), OrgID: orgID, DisplayName: displayName, ReportingTimezone: "Etc/UTC",
		})
		if err != nil {
			t.Fatalf("CreateProject(%s): %v", displayName, err)
		}
		return project.ID
	}
	addMember := func(orgID string, role coreorgs.Role) string {
		id := xid.New().String()
		_, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: id, Email: id + "@example.com", PasswordHash: "x"})
		if err != nil {
			t.Fatalf("CreateCustomer: %v", err)
		}
		_, err = write.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgID, CustomerID: id, Role: role.String()})
		if err != nil {
			t.Fatalf("CreateOrgMember(%s): %v", role, err)
		}
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			Issuer:    coreauth.Issuer,
			Subject:   id,
			Audience:  jwt.ClaimStrings{coreauth.Audience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}).SignedString(secret)
		if err != nil {
			t.Fatalf("sign JWT: %v", err)
		}
		return token
	}

	authorizer, err := authz.NewAuthorizer()
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}
	otel, err := otelconnect.NewInterceptor()
	if err != nil {
		t.Fatalf("otelconnect.NewInterceptor: %v", err)
	}
	orgs := coreorgs.NewService(db.PgRO, db.PgW, nil)
	service := appverification.NewService(db.PgW)
	path, handler := appverificationv1connect.NewAppVerificationServiceHandler(appverificationrpc.NewServer(service), rpc.HandlerOptions(otel, authorizer, orgs))
	mux := http.NewServeMux()
	mux.Handle(path, authn.NewMiddleware(rpc.WithJWTAuth(secret, dbread.New(db.PgRO))).Wrap(handler))
	httpServer := httptest.NewServer(rpc.WithCorrelationID(mux))
	t.Cleanup(httpServer.Close)

	orgID := createOrg()
	return dashboard{
		service:          service,
		client:           appverificationv1connect.NewAppVerificationServiceClient(httpServer.Client(), httpServer.URL),
		adminJWT:         addMember(orgID, coreorgs.RoleAdmin),
		memberJWT:        addMember(orgID, coreorgs.RoleMember),
		projectID:        createProject(orgID, "Primary"),
		siblingProjectID: createProject(orgID, "Sibling"),
		foreignProjectID: createProject(createOrg(), "Foreign"),
	}
}

func scoped[T any](jwt, projectID string, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	if jwt != "" {
		req.Header().Set("Authorization", "Bearer "+jwt)
	}
	if projectID != "" {
		req.Header().Set(rpc.HeaderProjectID, projectID)
	}
	return req
}
