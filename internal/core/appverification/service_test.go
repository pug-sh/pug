package appverification_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/appverification"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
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
				if !errors.Is(err, appverification.ErrInvalidInput) {
					t.Errorf("NormalizeAppID(%s, %q) = %q, %v; want ErrInvalidInput", tt.provider, tt.input, got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("NormalizeAppID(%s, %q) = %q, %v; want %q", tt.provider, tt.input, got, err, tt.want)
			}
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
		t.Helper()
		row, err := svc.Create(ctx, orgID, projectID, admin, appverification.GooglePlay, input)
		if err != nil {
			t.Fatalf("Create(%q): %v", input, err)
		}
		return row
	}
	confirm := func(context.Context, appverification.Claim) (string, error) { return "", nil }
	a := create(orgA, projectA, adminA, "com.example.pug")
	if a.State != appverification.PendingVerifier {
		t.Fatalf("new claim state = %s, want %s", a.State, appverification.PendingVerifier)
	}
	if again := create(orgA, projectA, adminA, "https://play.google.com/store/apps/details?id=com.example.pug"); again.ID != a.ID {
		t.Fatalf("Create of the same app by URL = claim %s, want the pending claim %s", again.ID, a.ID)
	}
	b := create(orgB, projectB, adminB, a.AppID)
	_, err := svc.Get(ctx, orgA, projectA, b.ID, adminA)
	if !errors.Is(err, appverification.ErrNotFound) {
		t.Fatalf("Get of another project's claim: err = %v, want ErrNotFound", err)
	}
	_, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgA, CustomerID: adminB, Role: "ORG_ROLE_MEMBER"})
	if err != nil {
		t.Fatalf("CreateOrgMember: %v", err)
	}
	_, err = svc.Get(ctx, orgA, projectA, a.ID, adminB)
	if !errors.Is(err, appverification.ErrForbidden) {
		t.Fatalf("Get as a member: err = %v, want ErrForbidden", err)
	}
	_, err = svc.List(ctx, orgA, projectA, "", adminB, 10)
	if !errors.Is(err, appverification.ErrForbidden) {
		t.Fatalf("List as a member: err = %v, want ErrForbidden", err)
	}
	_, err = svc.Create(ctx, orgA, projectA, adminB, appverification.GooglePlay, a.AppID)
	if !errors.Is(err, appverification.ErrForbidden) {
		t.Fatalf("Create as a member: err = %v, want ErrForbidden", err)
	}

	emailA := "pug-a@example.iam.gserviceaccount.com"
	emailB := "pug-b@example.iam.gserviceaccount.com"
	_, err = svc.Assign(ctx, projectA, a.ID, "operator", emailA, "000101")
	if !errors.Is(err, appverification.ErrInvalidInput) {
		t.Fatalf("Assign of a zero-padded account ID: err = %v, want ErrInvalidInput", err)
	}
	// The next Assign shows the rejected one left the claim pending and the email free.
	_, err = svc.Assign(ctx, projectA, a.ID, "operator", emailA, "101")
	if err != nil {
		t.Fatalf("Assign(%s, 101): %v", emailA, err)
	}
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailA, "102")
	if !errors.Is(err, appverification.ErrConflict) {
		t.Fatalf("Assign of a reserved email: err = %v, want ErrConflict", err)
	}
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailB, "101")
	if !errors.Is(err, appverification.ErrConflict) {
		t.Fatalf("Assign of a reserved account ID: err = %v, want ErrConflict", err)
	}
	_, err = svc.Assign(ctx, projectB, b.ID, "operator", emailB, "102")
	if err != nil {
		t.Fatalf("Assign(%s, 102): %v", emailB, err)
	}

	unavailable := errors.New("store unavailable")
	_, err = svc.Verify(ctx, projectA, a.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "", unavailable
	})
	if !errors.Is(err, unavailable) {
		t.Fatalf("Verify with the store down: err = %v, want %v", err, unavailable)
	}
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
	isConflict := func(err error) bool { return errors.Is(err, appverification.ErrConflict) }
	if !slices.Contains(results, nil) || !slices.ContainsFunc(results, isConflict) {
		t.Fatalf("concurrent Verify results = %v, want one success and one ErrConflict", results)
	}
	currentA, err := svc.Get(ctx, orgA, projectA, a.ID, adminA)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	winner, loser, winnerAdmin, loserOrg, loserAdmin := a, b, adminA, orgB, adminB
	if currentA.State != appverification.Verified {
		winner, loser, winnerAdmin, loserOrg, loserAdmin = b, a, adminB, orgA, adminA
	}
	first, err := svc.Verify(ctx, winner.ProjectID, winner.ID, "operator", confirm)
	if err != nil {
		t.Fatalf("Verify of the winning claim: %v", err)
	}
	if first.State != appverification.Verified || first.VerifiedAt.IsZero() {
		t.Fatalf("Verify of the winning claim = %s at %v, want %s with a time", first.State, first.VerifiedAt, appverification.Verified)
	}
	again, err := svc.Verify(ctx, winner.ProjectID, winner.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "", errors.New("verified claim should not call the provider twice")
	})
	if err != nil {
		t.Fatalf("Verify of a verified claim: %v", err)
	}
	if !again.VerifiedAt.Equal(first.VerifiedAt) {
		t.Fatalf("Verify of a verified claim moved verified_at from %v to %v", first.VerifiedAt, again.VerifiedAt)
	}
	_, err = projectSvc.DeleteProjectByOperator(ctx, winner.ProjectID, winnerAdmin)
	if err != nil {
		t.Fatalf("DeleteProjectByOperator: %v", err)
	}
	late, err := svc.Verify(ctx, loser.ProjectID, loser.ID, "operator", confirm)
	if err != nil {
		t.Fatalf("Verify after the winning project was deleted: %v", err)
	}
	if late.State != appverification.Verified {
		t.Fatalf("Verify after the winning project was deleted = %s, want %s", late.State, appverification.Verified)
	}

	draft := create(loserOrg, loser.ProjectID, loserAdmin, "com.example.late")
	_, err = svc.Assign(ctx, draft.ProjectID, draft.ID, "operator", "pug-c@example.iam.gserviceaccount.com", "103")
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	_, err = svc.Verify(ctx, draft.ProjectID, draft.ID, "operator", func(ctx context.Context, _ appverification.Claim) (string, error) {
		_, revokeErr := svc.RevokeByOperator(ctx, draft.ProjectID, draft.ID, "operator")
		return "", revokeErr
	})
	if !errors.Is(err, appverification.ErrInvalidState) {
		t.Fatalf("Verify of a claim revoked during the store lookup: err = %v, want ErrInvalidState", err)
	}

	draft = create(loserOrg, loser.ProjectID, loserAdmin, "com.example.late")
	_, err = svc.Assign(ctx, draft.ProjectID, draft.ID, "operator", "pug-d@example.iam.gserviceaccount.com", "104")
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	_, err = svc.Verify(ctx, draft.ProjectID, draft.ID, "operator", func(ctx context.Context, _ appverification.Claim) (string, error) {
		_, deleteErr := projectSvc.DeleteProjectByOperator(ctx, draft.ProjectID, loserAdmin)
		return "", deleteErr
	})
	if !errors.Is(err, appverification.ErrNotFound) {
		t.Fatalf("Verify of a claim whose project was deleted during the store lookup: err = %v, want ErrNotFound", err)
	}
	// Verify stops at the deleted project without reading the claim, so read the
	// row itself: deleting the project revoked it.
	var state string
	if err := pg.PgW.QueryRow(ctx, "select state from app_verification_claims where id = $1", draft.ID).Scan(&state); err != nil {
		t.Fatalf("read the claim: %v", err)
	}
	if state != string(appverification.Revoked) {
		t.Fatalf("claim state after its project was deleted during the store lookup = %s, want %s", state, appverification.Revoked)
	}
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
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const invite = "pug-verifier-a@example.com"
	const keyID = "ABCDEFGHIJ"
	_, err = svc.Assign(ctx, project, claim.ID, "operator", invite, "")
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	_, err = svc.Verify(ctx, project, claim.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		t.Fatal("store lookup called before binding the individual key")
		return "", nil
	})
	if !errors.Is(err, appverification.ErrInvalidState) {
		t.Fatalf("Verify before binding a key: err = %v, want ErrInvalidState", err)
	}
	_, err = svc.BindAppleKey(ctx, project, claim.ID, "operator", keyID)
	if err != nil {
		t.Fatalf("BindAppleKey: %v", err)
	}

	_, err = svc.Verify(ctx, project, claim.ID, "operator", func(ctx context.Context, c appverification.Claim) (string, error) {
		if c.AppleKeyID != keyID || c.AppID != "12345" {
			t.Errorf("store lookup got key %q for app %q, want key %q for app 12345", c.AppleKeyID, c.AppID, keyID)
		}
		_, err := pg.PgW.Exec(ctx, "update app_verification_claims set expires_at = clock_timestamp() where project_id = $1 and id = $2", project, claim.ID)
		return "com.example.original", err
	})
	if !errors.Is(err, appverification.ErrInvalidState) {
		t.Fatalf("Verify of a claim that expired during the store lookup: err = %v, want ErrInvalidState", err)
	}
	expired, err := svc.Get(ctx, org, project, claim.ID, admin)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if expired.State != appverification.Expired {
		t.Fatalf("state after expiry = %s, want %s", expired.State, appverification.Expired)
	}
	replacement, err := svc.Create(ctx, org, project, admin, appverification.AppStoreConnect, "12345")
	if err != nil {
		t.Fatalf("Create after expiry: %v", err)
	}
	if replacement.ID == claim.ID {
		t.Fatalf("Create after expiry returned the expired claim %s, want a new one", claim.ID)
	}

	// Exercise the cascade used by project purge. The issuance ledger has no
	// claim/project foreign key and must continue to deny both old identifiers.
	_, err = pg.PgW.Exec(ctx, "delete from projects where id = $1", project)
	if err != nil {
		t.Fatalf("delete project: %v", err)
	}
	_, err = svc.Get(ctx, org, project, claim.ID, admin)
	if !errors.Is(err, appverification.ErrNotFound) {
		t.Fatalf("Get after the project was purged: err = %v, want ErrNotFound", err)
	}
	// Get reads claims through live projects, so count the rows themselves.
	var left int
	if err := pg.PgW.QueryRow(ctx, "select count(*) from app_verification_claims where project_id = $1", project).Scan(&left); err != nil {
		t.Fatalf("count the purged project's claims: %v", err)
	}
	if left != 0 {
		t.Fatalf("purging the project left %d of its claims", left)
	}

	next, err := svc.Create(ctx, otherOrg, otherProject, otherAdmin, appverification.AppStoreConnect, "12345")
	if err != nil {
		t.Fatalf("Create in another project: %v", err)
	}
	_, err = svc.Assign(ctx, otherProject, next.ID, "operator", "PUG-VERIFIER-A@example.com", "")
	if !errors.Is(err, appverification.ErrConflict) {
		t.Fatalf("Assign of a retired invite email: err = %v, want ErrConflict", err)
	}
	_, err = svc.Assign(ctx, otherProject, next.ID, "operator", "pug-verifier-b@example.com", "")
	if err != nil {
		t.Fatalf("Assign of a fresh invite email: %v", err)
	}
	_, err = svc.BindAppleKey(ctx, otherProject, next.ID, "operator", keyID)
	if !errors.Is(err, appverification.ErrConflict) {
		t.Fatalf("BindAppleKey of a retired key: err = %v, want ErrConflict", err)
	}
	_, err = svc.BindAppleKey(ctx, otherProject, next.ID, "operator", "A123456789")
	if err != nil {
		t.Fatalf("BindAppleKey of a fresh key: %v", err)
	}
	verified, err := svc.Verify(ctx, otherProject, next.ID, "operator", func(context.Context, appverification.Claim) (string, error) {
		return "com.example.original", nil
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.State != appverification.Verified || verified.BundleID != "com.example.original" {
		t.Fatalf("Verify = %s with bundle %q, want %s with com.example.original", verified.State, verified.BundleID, appverification.Verified)
	}
}

func TestVerifyRechecksDeadlineAfterWait(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	w := dbwrite.New(pg.PgW)
	projectSvc := projects.NewService(pg.PgRO, pg.PgW, nil)
	svc := appverification.NewService(pg.PgW)
	orgA, projectA, adminA := newClaimProject(t, w, projectSvc, "Expiring claim")
	orgB, projectB, adminB := newClaimProject(t, w, projectSvc, "Competing claim")

	mine, err := svc.Create(ctx, orgA, projectA, adminA, appverification.GooglePlay, "com.example.race")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	theirs, err := svc.Create(ctx, orgB, projectB, adminB, appverification.GooglePlay, "com.example.race")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Assign(ctx, projectA, mine.ID, "operator", "pug-e@example.iam.gserviceaccount.com", "105"); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if _, err := svc.Assign(ctx, projectB, theirs.ID, "operator", "pug-f@example.iam.gserviceaccount.com", "106"); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	// Another project's verify of the same app holds its verified row, uncommitted.
	other, err := pg.PgW.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if _, err := other.Exec(ctx, "update app_verification_claims set state = 'verified' where id = $1", theirs.ID); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := svc.Verify(ctx, projectA, mine.ID, "operator", func(ctx context.Context, _ appverification.Claim) (string, error) {
			// A second is time enough for the update to pass its deadline check.
			_, err := pg.PgW.Exec(ctx, "update app_verification_claims set expires_at = clock_timestamp() + interval '1 second' where id = $1", mine.ID)
			return "", err
		})
		result <- err
	}()
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-result:
			t.Fatalf("Verify returned before it waited on the other verify: %v", err)
		default:
		}
		if err := pg.PgW.QueryRow(ctx, `select count(*) from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	// The deadline passes while the update waits, and then the other verify fails.
	for expired := false; !expired; time.Sleep(10 * time.Millisecond) {
		if err := pg.PgW.QueryRow(ctx, "select expires_at <= clock_timestamp() from app_verification_claims where id = $1", mine.ID).Scan(&expired); err != nil {
			t.Fatal(err)
		}
	}
	if err := other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, appverification.ErrInvalidState) {
			t.Fatalf("Verify that waited past the claim's deadline: err = %v, want ErrInvalidState", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Verify never returned after the other verify ended")
	}
	got, err := svc.Get(ctx, orgA, projectA, mine.ID, adminA)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != appverification.Expired {
		t.Fatalf("state after a verify that waited past the deadline = %s, want %s", got.State, appverification.Expired)
	}
}

func newClaimProject(t *testing.T, w *dbwrite.Queries, projectSvc *projects.Service, name string) (string, string, string) {
	t.Helper()
	ctx := t.Context()
	orgID, admin := xid.New().String(), xid.New().String()
	_, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: name})
	if err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	_, err = w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID: admin, Email: admin + "@example.com", DisplayName: "Admin", PasswordHash: "h",
	})
	if err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}
	_, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{OrgID: orgID, CustomerID: admin, Role: "ORG_ROLE_ADMIN"})
	if err != nil {
		t.Fatalf("CreateOrgMember: %v", err)
	}
	project, err := projectSvc.CreateProject(ctx, orgID, name, "Etc/UTC")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	return orgID, project.ID, admin
}
