package customers_test

import (
	"context"
	"errors"
	"testing"
	"time"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	corecustomers "github.com/pug-sh/pug/internal/core/customers"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestSetPassword_ThenSignInSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	write := dbwrite.New(db.PgW)
	ctx := context.Background()

	if _, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: "cust-setpw", Email: "setpw@example.com", DisplayName: "", PasswordHash: "", PictureUri: ""}); err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}

	svc := corecustomers.NewService(db.PgW)
	if err := svc.SetPassword(ctx, "cust-setpw", "brand-new-password"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	authSvc, err := coreauth.NewServiceForTest(ctx, db.PgRO, db.PgW, []byte("test-secret-key-for-jwt"), stubPublisher{})
	if err != nil {
		t.Fatalf("NewServiceForTest: %v", err)
	}
	if _, err := authSvc.SignInWithEmail(ctx, "setpw@example.com", "brand-new-password"); err != nil {
		t.Fatalf("SignInWithEmail after SetPassword: %v", err)
	}
}

// SetPassword overwrites any existing hash: after re-setting, the old password
// no longer authenticates and the new one does.
func TestSetPassword_OverwritesExistingHash(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	write := dbwrite.New(db.PgW)
	ctx := context.Background()

	if _, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: "cust-setpw-ow", Email: "setpw-ow@example.com", DisplayName: "", PasswordHash: "", PictureUri: ""}); err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}

	svc := corecustomers.NewService(db.PgW)
	if err := svc.SetPassword(ctx, "cust-setpw-ow", "first-password"); err != nil {
		t.Fatalf("SetPassword first: %v", err)
	}
	if err := svc.SetPassword(ctx, "cust-setpw-ow", "second-password"); err != nil {
		t.Fatalf("SetPassword second: %v", err)
	}

	authSvc, err := coreauth.NewServiceForTest(ctx, db.PgRO, db.PgW, []byte("test-secret-key-for-jwt"), stubPublisher{})
	if err != nil {
		t.Fatalf("NewServiceForTest: %v", err)
	}
	if _, err := authSvc.SignInWithEmail(ctx, "setpw-ow@example.com", "first-password"); !errors.Is(err, coreauth.ErrInvalidCredentials) {
		t.Fatalf("old password should be rejected after overwrite, got %v", err)
	}
	if _, err := authSvc.SignInWithEmail(ctx, "setpw-ow@example.com", "second-password"); err != nil {
		t.Fatalf("new password should authenticate, got %v", err)
	}
}

type stubPublisher struct{}

func (stubPublisher) Publish(context.Context, string, []byte) error { return nil }

func TestSetPasswordRefusedWhereSSOIsRequired(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	write := dbwrite.New(db.PgW)
	ctx := context.Background()
	orgs := coreorgs.NewService(db.PgRO, db.PgW, nil)

	for _, c := range []dbwrite.CreateCustomerParams{
		{ID: "cust-admin", Email: "admin@acme.com"},
		{ID: "cust-bob", Email: "bob@acme.com"},
		{ID: "cust-carol", Email: "carol@globex.com"},
	} {
		if _, err := write.CreateCustomer(ctx, c); err != nil {
			t.Fatalf("CreateCustomer: %v", err)
		}
	}
	org, err := orgs.CreateOrgWithDefaults(ctx, "cust-admin", "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	d, err := orgs.VerifyDomainByOperator(ctx, org.ID, "acme.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := coreorgs.MarkSSOSeenInTx(ctx, write, "acme.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := orgs.UpdateDomain(ctx, org.ID, d.ID, true); err != nil {
		t.Fatal(err)
	}

	svc := corecustomers.NewService(db.PgW)
	err = svc.SetPassword(ctx, "cust-bob", "brand-new-password")
	if ssoErr, ok := errors.AsType[*coreorgs.SSORequiredError](err); !ok || ssoErr.Domain != "acme.com" {
		t.Fatalf("err = %v, want SSORequiredError for acme.com", err)
	}
	if err := svc.SetPassword(ctx, "cust-carol", "brand-new-password"); err != nil {
		t.Fatalf("another domain: %v", err)
	}
}

func TestAnalyticsOptOut(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	for id, email := range map[string]string{"ada": "ada@example.com", "bo": "bo@example.com"} {
		if _, err := dbwrite.New(db.PgW).CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: id, Email: email}); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(id string) dbread.Customer {
		t.Helper()
		c, err := dbread.New(db.PgW).GetCustomerByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	never, svc := stored("ada"), corecustomers.NewService(db.PgW)

	if _, err := svc.OptOutOfAnalytics(ctx, "nobody@example.com", "ops"); !errors.Is(err, corecustomers.ErrNotFound) {
		t.Errorf("opting out an account that doesn't exist: %v", err)
	}
	if _, err := svc.OptInToAnalytics(ctx, "nobody@example.com"); !errors.Is(err, corecustomers.ErrNotFound) {
		t.Errorf("opting in an account that doesn't exist: %v", err)
	}
	if before, err := svc.OptOutOfAnalytics(ctx, "ADA@example.com", "ops/1"); err != nil || before != never {
		t.Errorf("opted out, it was %+v, %v; want %+v", before, err, never)
	}
	out := stored("ada")
	if out.AnalyticsOptOutActor.String != "ops/1" || time.Since(out.AnalyticsOptOutTime.Time) > time.Minute {
		t.Errorf("opted out, it is %+v; want the actor and the time of now", out)
	}
	if before, err := svc.OptOutOfAnalytics(ctx, "ada@example.com", "ops/2"); err != nil || before != out || stored("ada") != out {
		t.Errorf("opted out twice, it was %+v, %v, and is %+v; want both %+v", before, err, stored("ada"), out)
	}
	if bo := stored("bo"); bo.AnalyticsOptOutTime.Valid {
		t.Errorf("Bo is opted out too: %+v", bo)
	}
	if _, err := svc.OptOutOfAnalytics(ctx, "bo@example.com", "ops/3"); err != nil {
		t.Error(err)
	}
	if before, err := svc.OptInToAnalytics(ctx, "ada@example.com"); err != nil || before != out {
		t.Errorf("opted in, it was %+v, %v; want %+v", before, err, out)
	}
	in := stored("ada")
	if in.AnalyticsOptOutTime.Valid || in.AnalyticsOptOutActor.Valid || !in.AnalyticsOptInTime.Time.After(out.AnalyticsOptOutTime.Time) {
		t.Errorf("opted in, it is %+v; want only the time of now", in)
	}
	if before, err := svc.OptInToAnalytics(ctx, "ada@example.com"); err != nil || before != in || stored("ada") != in {
		t.Errorf("opted in twice, it was %+v, %v, and is %+v; want both %+v", before, err, stored("ada"), in)
	}
	if bo := stored("bo"); !bo.AnalyticsOptOutTime.Valid {
		t.Errorf("Bo is opted in too: %+v", bo)
	}
}
