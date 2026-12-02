package affiliates

import (
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/app/cron"
	coreaffiliates "github.com/pug-sh/pug/internal/core/affiliates"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestRunIsANoOpWhileTheProgramIsOff(t *testing.T) {
	t.Setenv("PUG_ENDORSELY_API_SECRET", "")
	t.Setenv("PUG_ENDORSELY_ORG_ID", "")
	t.Setenv("DATABASE_URL", "postgres://unreachable.invalid/pug")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run = %v, want nil with the program off", err)
	}
}

func TestRunRefusesHalfAConfig(t *testing.T) {
	t.Setenv("PUG_ENDORSELY_API_SECRET", "sec")
	t.Setenv("PUG_ENDORSELY_ORG_ID", "")
	t.Setenv("DATABASE_URL", "postgres://unreachable.invalid/pug")
	if err := Run(t.Context()); err == nil || !strings.Contains(err.Error(), "endorsely config") {
		t.Fatalf("Run with only the secret = %v, want an endorsely config error", err)
	}
}

// A failed pass is the CronJob's only failure signal. No referral waits for its
// lead, so the pass calls nothing.
func TestRunFailsWhenThePassFails(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	turnOn(t, pg)
	seedPayment(t, pg, coreaffiliates.StateUnknown)

	if err := Run(t.Context()); err == nil || !strings.Contains(err.Error(), "may or may not be in Endorsely") {
		t.Fatalf("Run = %v, want the unknown payment to fail it", err)
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	turnOn(t, pg)
	seedPayment(t, pg, coreaffiliates.StateSending)

	ctx := t.Context()
	holder, err := pg.PgW.Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder tx: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(ctx, int64(cron.LockAffiliates)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}

	if err := Run(ctx); err != nil {
		t.Fatalf("Run = %v, want nil while another pass holds the lock", err)
	}
	// A pass would have marked the leftover sending row unknown.
	if n, err := dbread.New(pg.PgW).CountAffiliatePaymentsInState(ctx, coreaffiliates.StateSending); err != nil || n != 1 {
		t.Errorf("sending rows = %d, %v; want 1: the pass ran beside the lock holder", n, err)
	}
}

func turnOn(t *testing.T, pg *testutil.TestPostgres) {
	t.Helper()
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("PUG_ENDORSELY_API_SECRET", "sec")
	t.Setenv("PUG_ENDORSELY_ORG_ID", "org")
	t.Setenv("PUG_BILLING_ENABLED", "false")
}

func seedPayment(t *testing.T, pg *testutil.TestPostgres, state string) {
	t.Helper()
	w := dbwrite.New(pg.PgW)
	org, err := w.CreateOrg(t.Context(), dbwrite.CreateOrgParams{ID: xid.New().String(), DisplayName: "Org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.CreateAffiliatePayment(t.Context(), dbwrite.CreateAffiliatePaymentParams{
		AmountCents: 4000, Currency: "USD", OrgID: org.ID, PaidAt: postgres.NewTimestamptz(time.Now()),
		Provider: "dodo", ProviderPaymentID: "pay_1", ReferralID: "ref-jane", State: state,
	}); err != nil {
		t.Fatal(err)
	}
}
