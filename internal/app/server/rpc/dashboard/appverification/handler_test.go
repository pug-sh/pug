package appverification_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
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
		resp, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.CreateRequest{
			Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY.Enum(),
			AppIdOrUrl: proto.String(app),
		}))
		require.NoError(t, err)
		return resp.Msg.GetClaim()
	}

	first := createGoogle("https://play.google.com/store/apps/details?id=" + googleID)
	require.Equal(t, googleID, first.GetAppId())
	require.Equal(t, f.projectID, first.GetProjectId())
	require.Equal(t, appverificationv1.ClaimState_CLAIM_STATE_PENDING_VERIFIER, first.GetState())
	require.Nil(t, first.GetStoreInvitation())
	require.Nil(t, first.GetVerifyTime())
	require.WithinDuration(t, first.GetCreateTime().AsTime().Add(7*24*time.Hour), first.GetExpireTime().AsTime(), time.Second)
	require.Equal(t, first.GetId(), createGoogle(googleID).GetId())

	const inviteEmail = "test-verifier@pug-verifiers.iam.gserviceaccount.com"
	const verifierID = "100000000000000000000"
	_, err := f.service.Assign(ctx, f.projectID, first.GetId(), "operator", inviteEmail, verifierID)
	require.NoError(t, err)
	id := proto.String(first.GetId())
	get, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.GetRequest{ClaimId: id}))
	require.NoError(t, err)
	awaiting := get.Msg.GetClaim()
	require.Equal(t, appverificationv1.ClaimState_CLAIM_STATE_AWAITING_STORE_ACCESS, awaiting.GetState())
	require.Equal(t, inviteEmail, awaiting.GetStoreInvitation().GetEmail())
	require.Contains(t, awaiting.GetStoreInvitation().GetInstructions(), "View app information (read-only)")
	wire, err := protojson.Marshal(awaiting)
	require.NoError(t, err)
	require.NotContains(t, string(wire), verifierID)

	apple, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.CreateRequest{
		Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_APP_STORE_CONNECT.Enum(),
		AppIdOrUrl: proto.String("https://apps.apple.com/us/app/catalog/id1234567890"),
	}))
	require.NoError(t, err)
	require.Equal(t, "1234567890", apple.Msg.GetClaim().GetAppId())

	appleClaimID := apple.Msg.GetClaim().GetId()
	const appleInvite = "apple-verifier@example.com"
	const appleKeyID = "ABCDEF1234"
	_, err = f.service.Assign(ctx, f.projectID, appleClaimID, "operator", appleInvite, "")
	require.NoError(t, err)
	_, err = f.service.BindAppleKey(ctx, f.projectID, appleClaimID, "operator", appleKeyID)
	require.NoError(t, err)
	appleReq := &appverificationv1.GetRequest{ClaimId: proto.String(appleClaimID)}
	appleAwaiting, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appleReq))
	require.NoError(t, err)
	appleInvitation := appleAwaiting.Msg.GetClaim().GetStoreInvitation()
	require.Equal(t, appleInvite, appleInvitation.GetEmail())
	require.Contains(t, appleInvitation.GetInstructions(), "Users and Access")
	wire, err = protojson.Marshal(appleAwaiting.Msg.GetClaim())
	require.NoError(t, err)
	require.NotContains(t, string(wire), appleKeyID)

	const bundleID = "com.example.apple-catalog"
	verified, err := f.service.Verify(ctx, f.projectID, appleClaimID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return bundleID, nil
	})
	require.NoError(t, err)
	appleVerified, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, appleReq))
	require.NoError(t, err)
	require.Equal(t, appverificationv1.ClaimState_CLAIM_STATE_VERIFIED, appleVerified.Msg.GetClaim().GetState())
	require.Equal(t, bundleID, appleVerified.Msg.GetClaim().GetBundleId())
	require.True(t, verified.VerifiedAt.Equal(appleVerified.Msg.GetClaim().GetVerifyTime().AsTime()))
	require.Nil(t, appleVerified.Msg.GetClaim().GetStoreInvitation())

	from, err := f.client.List(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.ListRequest{PageSize: proto.Int32(1)}))
	require.NoError(t, err)
	require.Len(t, from.Msg.GetClaims(), 1)
	require.Equal(t, apple.Msg.GetClaim().GetId(), from.Msg.GetClaims()[0].GetId())
	require.NotEmpty(t, from.Msg.GetNextPageToken())
	tail, err := f.client.List(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.ListRequest{
		PageSize:  proto.Int32(1),
		PageToken: proto.String(from.Msg.GetNextPageToken()),
	}))
	require.NoError(t, err)
	require.Len(t, tail.Msg.GetClaims(), 1)
	require.Equal(t, first.GetId(), tail.Msg.GetClaims()[0].GetId())
	require.Empty(t, tail.Msg.GetNextPageToken())

	revoked, err := f.client.Revoke(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.RevokeRequest{ClaimId: id}))
	require.NoError(t, err)
	require.Equal(t, appverificationv1.ClaimState_CLAIM_STATE_REVOKED, revoked.Msg.GetClaim().GetState())
	require.Nil(t, revoked.Msg.GetClaim().GetStoreInvitation())
	require.NotEqual(t, first.GetId(), createGoogle(googleID).GetId())
}

func TestAppClaimsRequireOrgAdminAndStayInProject(t *testing.T) {
	f := newDashboard(t)
	ctx := t.Context()
	newClaim := &appverificationv1.CreateRequest{
		Provider:   appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY.Enum(),
		AppIdOrUrl: proto.String("com.example.hidden"),
	}
	created, err := f.client.Create(ctx, scoped(f.adminJWT, f.projectID, newClaim))
	require.NoError(t, err)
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
			require.Equal(t, tc.code, connect.CodeOf(err), "%v", err)
			_, err = f.client.Revoke(ctx, scoped(tc.jwt, tc.projectID, &appverificationv1.RevokeRequest{ClaimId: id}))
			require.Equal(t, tc.code, connect.CodeOf(err), "%v", err)
		})
	}

	for _, apiKey := range []string{"pub_sdk-key", "prv_analytics-key"} {
		req := scoped("", f.projectID, newClaim)
		req.Header().Set(rpc.HeaderAPIKey, apiKey)
		_, err := f.client.Create(ctx, req)
		require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "%v", err)
	}

	list, err := f.client.List(ctx, scoped(f.adminJWT, f.siblingProjectID, &appverificationv1.ListRequest{}))
	require.NoError(t, err)
	require.Empty(t, list.Msg.GetClaims())
	_, err = f.client.Get(ctx, scoped(f.adminJWT, f.siblingProjectID, &appverificationv1.GetRequest{ClaimId: id}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%v", err)
	_, err = f.client.Revoke(ctx, scoped(f.adminJWT, f.siblingProjectID, &appverificationv1.RevokeRequest{ClaimId: id}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%v", err)

	get, err := f.client.Get(ctx, scoped(f.adminJWT, f.projectID, &appverificationv1.GetRequest{ClaimId: id}))
	require.NoError(t, err)
	require.Equal(t, appverificationv1.ClaimState_CLAIM_STATE_PENDING_VERIFIER, get.Msg.GetClaim().GetState())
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
		require.NoError(t, err)
		return org.ID
	}
	createProject := func(orgID, displayName string) string {
		project, err := write.CreateProject(ctx, dbwrite.CreateProjectParams{
			ID: xid.New().String(), OrgID: orgID, DisplayName: displayName, ReportingTimezone: "Etc/UTC",
		})
		require.NoError(t, err)
		return project.ID
	}
	addMember := func(orgID string, role coreorgs.Role) string {
		id := xid.New().String()
		_, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: id, Email: id + "@example.com", PasswordHash: "x"})
		require.NoError(t, err)
		_, err = write.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgID, CustomerID: id, Role: role.String()})
		require.NoError(t, err)
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			Issuer:    coreauth.Issuer,
			Subject:   id,
			Audience:  jwt.ClaimStrings{coreauth.Audience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}).SignedString(secret)
		require.NoError(t, err)
		return token
	}

	authorizer, err := authz.NewAuthorizer()
	require.NoError(t, err)
	otel, err := otelconnect.NewInterceptor()
	require.NoError(t, err)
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
