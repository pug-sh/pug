package appverification_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/appverification"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestNormalizeStoreApp(t *testing.T) {
	tests := []struct {
		provider appverification.Provider
		input    string
		want     string
	}{
		{appverification.GooglePlay, "com.Example.product2", "com.Example.product2"},
		{appverification.GooglePlay, "https://play.google.com/store/apps/details?id=com.example.app&hl=en", "com.example.app"},
		{appverification.GooglePlay, "https://play.google.com/store/apps/details?id=com.example.app&id=com.example.other", ""},
		{appverification.GooglePlay, "https://play.google.com@other.example/store/apps/details?id=com.example.app", ""},
		{appverification.GooglePlay, "com.2bad", ""},
		{appverification.AppStoreConnect, "012345", "12345"},
		{appverification.AppStoreConnect, "https://apps.apple.com/us/app/example/id12345?pt=1", "12345"},
		{appverification.AppStoreConnect, "https://apps.apple.com/app/id12345", "12345"},
		{appverification.AppStoreConnect, "https://apps.apple.com/us/other/id12345", ""},
		{appverification.AppStoreConnect, "https://other.example/us/app/id12345", ""},
		{appverification.AppStoreConnect, "0", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := appverification.NormalizeAppID(tt.provider, tt.input)
			if tt.want == "" {
				require.ErrorIs(t, err, appverification.ErrInvalidInput)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestClaimLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	redis := testutil.SetupRedis(t)
	w := dbwrite.New(pg.PgW)
	projectSvc := projects.NewService(pg.PgRO, pg.PgW, projects.NewRepo(dbread.New(pg.PgW), redis.Client))
	svc := appverification.NewService(pg.PgW)

	orgA, projectA, adminA := newClaimProject(t, w, projectSvc, "App verification A")
	orgB, projectB, adminB := newClaimProject(t, w, projectSvc, "App verification B")

	create := func(orgID, projectID, admin, input string) appverification.Claim {
		row, err := svc.Create(ctx, orgID, projectID, admin, appverification.GooglePlay, input)
		require.NoError(t, err)
		return row
	}
	confirm := func(context.Context, appverification.Claim) (string, error) { return "", nil }
	a := create(orgA, projectA, adminA, "com.example.pug")
	require.Equal(t, appverification.PendingVerifier, a.State)
	require.Equal(t, a.ID, create(orgA, projectA, adminA, "https://play.google.com/store/apps/details?id=com.example.pug").ID)
	b := create(orgB, projectB, adminB, a.AppID)
	_, err := svc.Get(ctx, orgA, projectA, b.ID, adminA)
	require.ErrorIs(t, err, appverification.ErrNotFound)
	_, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgA, CustomerID: adminB, Role: "ORG_ROLE_MEMBER"})
	require.NoError(t, err)
	_, err = svc.Get(ctx, orgA, projectA, a.ID, adminB)
	require.ErrorIs(t, err, appverification.ErrForbidden)
	_, err = svc.List(ctx, orgA, projectA, "", adminB, 10)
	require.ErrorIs(t, err, appverification.ErrForbidden)
	_, err = svc.Create(ctx, orgA, projectA, adminB, appverification.GooglePlay, a.AppID)
	require.ErrorIs(t, err, appverification.ErrForbidden)

	emailA := "pug-a@example.iam.gserviceaccount.com"
	emailB := "pug-b@example.iam.gserviceaccount.com"
	_, err = svc.Assign(ctx, projectA, a.ID, "operator", emailA, "101")
	require.NoError(t, err)
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailA, "102")
	require.ErrorIs(t, err, appverification.ErrConflict)
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailB, "101")
	require.ErrorIs(t, err, appverification.ErrConflict)
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailB, "102")
	require.NoError(t, err)

	unavailable := errors.New("store unavailable")
	_, err = svc.Verify(ctx, projectA, a.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "", unavailable
	})
	require.ErrorIs(t, err, unavailable)
	resultCh := make(chan error, 2)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	for _, pending := range []appverification.Claim{a, b} {
		go func() {
			_, err := svc.Verify(ctx, pending.ProjectID, pending.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
				entered <- struct{}{}
				<-release
				return "", nil
			})
			resultCh <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case err := <-resultCh:
			close(release)
			t.Fatalf("verification stopped before store lookup: %v", err)
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("store lookups did not both start")
		}
	}
	close(release)
	results := []error{<-resultCh, <-resultCh}
	require.Contains(t, results, nil)
	require.Contains(t, results, appverification.ErrConflict)
	currentA, err := svc.Get(ctx, orgA, projectA, a.ID, adminA)
	require.NoError(t, err)
	winner, loser, winnerAdmin, loserOrg, loserAdmin := a, b, adminA, orgB, adminB
	if currentA.State != appverification.Verified {
		winner, loser, winnerAdmin, loserOrg, loserAdmin = b, a, adminB, orgA, adminA
	}
	first, err := svc.Verify(ctx, winner.ProjectID, winner.ID, "operator", confirm)
	require.NoError(t, err)
	require.Equal(t, appverification.Verified, first.State)
	require.False(t, first.VerifiedAt.IsZero())
	again, err := svc.Verify(ctx, winner.ProjectID, winner.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "", errors.New("verified claim should not call the provider twice")
	})
	require.NoError(t, err)
	require.Equal(t, first.VerifiedAt, again.VerifiedAt)
	_, err = projectSvc.DeleteProjectByOperator(ctx, winner.ProjectID, winnerAdmin)
	require.NoError(t, err)
	late, err := svc.Verify(ctx, loser.ProjectID, loser.ID, "operator", confirm)
	require.NoError(t, err)
	require.Equal(t, appverification.Verified, late.State)

	draft := create(loserOrg, loser.ProjectID, loserAdmin, "com.example.late")
	_, err = svc.Assign(ctx, draft.ProjectID, draft.ID, "operator", "pug-c@example.iam.gserviceaccount.com", "103")
	require.NoError(t, err)
	_, err = svc.Verify(ctx, draft.ProjectID, draft.ID, "operator", func(ctx context.Context, _ appverification.Claim) (string, error) {
		_, revokeErr := svc.RevokeByOperator(ctx, draft.ProjectID, draft.ID, "operator")
		return "", revokeErr
	})
	require.ErrorIs(t, err, appverification.ErrInvalidState)

	draft = create(loserOrg, loser.ProjectID, loserAdmin, "com.example.late")
	_, err = svc.Assign(ctx, draft.ProjectID, draft.ID, "operator", "pug-d@example.iam.gserviceaccount.com", "104")
	require.NoError(t, err)
	_, err = svc.Verify(ctx, draft.ProjectID, draft.ID, "operator", func(ctx context.Context, _ appverification.Claim) (string, error) {
		_, deleteErr := projectSvc.DeleteProjectByOperator(ctx, draft.ProjectID, loserAdmin)
		return "", deleteErr
	})
	require.ErrorIs(t, err, appverification.ErrNotFound)
}

func TestAppleClaimExpiresAndRetiresVerifier(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	w := dbwrite.New(pg.PgW)
	projectSvc := projects.NewService(pg.PgRO, pg.PgW, nil)
	org, project, admin := newClaimProject(t, w, projectSvc, "Apple verification")
	otherOrg, otherProject, otherAdmin := newClaimProject(t, w, projectSvc, "Other Apple project")
	svc := appverification.NewService(pg.PgW)

	claim, err := svc.Create(ctx, org, project, admin, appverification.AppStoreConnect, "12345")
	require.NoError(t, err)
	const invite = "pug-verifier-a@example.com"
	const keyID = "ABCDEFGHIJ"
	_, err = svc.Assign(ctx, project, claim.ID, "operator", invite, "")
	require.NoError(t, err)
	_, err = svc.Verify(ctx, project, claim.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		t.Fatal("store lookup called before binding the individual key")
		return "", nil
	})
	require.ErrorIs(t, err, appverification.ErrInvalidState)
	_, err = svc.BindAppleKey(ctx, project, claim.ID, "operator", keyID)
	require.NoError(t, err)

	_, err = svc.Verify(ctx, project, claim.ID, "operator", func(ctx context.Context, c appverification.Claim) (string, error) {
		require.Equal(t, keyID, c.AppleKeyID)
		require.Equal(t, "12345", c.AppID)
		_, err := pg.PgW.Exec(ctx, "update app_verification_claims set expires_at = clock_timestamp() where project_id = $1 and id = $2", project, claim.ID)
		return "com.example.original", err
	})
	require.ErrorIs(t, err, appverification.ErrInvalidState)
	expired, err := svc.Get(ctx, org, project, claim.ID, admin)
	require.NoError(t, err)
	require.Equal(t, appverification.Expired, expired.State)
	replacement, err := svc.Create(ctx, org, project, admin, appverification.AppStoreConnect, "12345")
	require.NoError(t, err)
	require.NotEqual(t, replacement.ID, claim.ID)

	// Exercise the cascade used by project purge. The issuance ledger has no
	// claim/project foreign key and must continue to deny both old identifiers.
	_, err = pg.PgW.Exec(ctx, "delete from projects where id = $1", project)
	require.NoError(t, err)
	_, err = svc.Get(ctx, org, project, claim.ID, admin)
	require.ErrorIs(t, err, appverification.ErrNotFound)

	next, err := svc.Create(ctx, otherOrg, otherProject, otherAdmin, appverification.AppStoreConnect, "12345")
	require.NoError(t, err)
	_, err = svc.Assign(ctx, otherProject, next.ID, "operator", "PUG-VERIFIER-A@example.com", "")
	require.ErrorIs(t, err, appverification.ErrConflict)
	_, err = svc.Assign(ctx, otherProject, next.ID, "operator", "pug-verifier-b@example.com", "")
	require.NoError(t, err)
	_, err = svc.BindAppleKey(ctx, otherProject, next.ID, "operator", keyID)
	require.ErrorIs(t, err, appverification.ErrConflict)
	_, err = svc.BindAppleKey(ctx, otherProject, next.ID, "operator", "A123456789")
	require.NoError(t, err)
	verified, err := svc.Verify(ctx, otherProject, next.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "com.example.original", nil
	})
	require.NoError(t, err)
	require.Equal(t, appverification.Verified, verified.State)
	require.Equal(t, "com.example.original", verified.BundleID)
}

func newClaimProject(t *testing.T, w *dbwrite.Queries, projectSvc *projects.Service, name string) (string, string, string) {
	t.Helper()
	ctx := t.Context()
	orgID, admin := xid.New().String(), xid.New().String()
	_, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: name})
	require.NoError(t, err)
	_, err = w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID: admin, Email: admin + "@example.com", DisplayName: "Admin", PasswordHash: "h",
	})
	require.NoError(t, err)
	_, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgID, CustomerID: admin, Role: "ORG_ROLE_ADMIN"})
	require.NoError(t, err)
	project, err := projectSvc.CreateProject(ctx, orgID, name, "Etc/UTC")
	require.NoError(t, err)
	return orgID, project.ID, admin
}
