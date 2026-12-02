package affiliates

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"

	coreaffiliates "github.com/pug-sh/pug/internal/core/affiliates"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestShowAndResolve(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	ctx := t.Context()
	w := dbwrite.New(pg.PgW)

	orgID, customerID := xid.New().String(), xid.New().String()
	if _, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: customerID, Email: "jane@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := coreaffiliates.StoreInTx(ctx, w, orgID, customerID, "ref-jane"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CreateAffiliatePayment(ctx, dbwrite.CreateAffiliatePaymentParams{
		AmountCents: 4000, Currency: "USD", OrgID: orgID, PaidAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		Provider: "dodo", ProviderPaymentID: "pay_1", ReferralID: "ref-jane", State: coreaffiliates.StateUnknown,
		Error: pgtype.Text{String: "endorsely: status 502: bad gateway", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	cli, err := New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)

	var out strings.Builder
	if err := cli.Show(ctx, &out, orgID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ref-jane", "jane@example.com", "waiting for the next pass", "pay_1", "40.00 USD", "unknown"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Show(org) lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := cli.Show(ctx, &out, ""); err != nil || !strings.Contains(out.String(), "pay_1") {
		t.Errorf("Show() = %q, %v; want the unknown payment", out.String(), err)
	}

	out.Reset()
	if err := cli.Resolve(ctx, &out, "pay_1", true, " "); err == nil || !strings.Contains(err.Error(), "--actor") {
		t.Errorf("Resolve with a blank actor = %v", err)
	}
	if err := cli.Resolve(ctx, &out, "pay_1", true, "jane/found-it"); err != nil || !strings.Contains(out.String(), "marked sent") {
		t.Fatalf("Resolve = %q, %v", out.String(), err)
	}
	if err := cli.Resolve(ctx, &out, "pay_1", false, "jane"); err == nil || !strings.Contains(err.Error(), "is sent, not unknown") {
		t.Errorf("Resolve of a sent payment = %v", err)
	}
	if err := cli.Resolve(ctx, &out, "pay_404", false, "jane"); !errors.Is(err, coreaffiliates.ErrPaymentNotFound) {
		t.Errorf("Resolve of an unknown id = %v", err)
	}
	out.Reset()
	if err := cli.Show(ctx, &out, orgID); err != nil || !strings.Contains(out.String(), "jane/found-it") {
		t.Errorf("Show(org) after resolve = %q, %v; want the actor", out.String(), err)
	}

	out.Reset()
	if err := cli.Retry(ctx, &out); err != nil || !strings.Contains(out.String(), "0 leads, 0 payments") {
		t.Errorf("Retry = %q, %v", out.String(), err)
	}
}
