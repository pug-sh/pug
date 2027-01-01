package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"

	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	billingv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/billing/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// fakeNames says whether orgs have names on their own domains, and counts how often
// it was asked.
type fakeNames struct {
	has   bool
	err   error
	asked int
}

func (f *fakeNames) OrgHasNames(context.Context, string) (bool, error) {
	f.asked++
	return f.has, f.err
}

// An org hears about names that it couldn't add now. Where its plan allows them nobody
// looks for any, since the dashboard asks for the status on every page.
func TestStatusReportsNamesWithoutAPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	yesterday := pgtype.Timestamptz{Time: time.Now().AddDate(0, 0, -1), Valid: true}
	for name, tc := range map[string]struct {
		billingOff bool
		sub        corebilling.SubStatus // of its subscription, if it has one
		yes        bool                  // an operator's
		until      pgtype.Timestamptz    // when that one ends
		has        bool                  // whether it has names
		want       bool
		asked      int
	}{
		"billing off":                     {billingOff: true, has: true},
		"never paid":                      {has: true, want: true, asked: 1},
		"never paid, and no names":        {asked: 1},
		"a subscription":                  {sub: corebilling.SubStatusActive, has: true},
		"a subscription whose card fails": {sub: corebilling.SubStatusPastDue, has: true},
		"a subscription that ended":       {sub: corebilling.SubStatusCancelled, has: true, want: true, asked: 1},
		"an operator's yes":               {yes: true, has: true},
		"an operator's yes that ended":    {yes: true, until: yesterday, has: true, want: true, asked: 1},
	} {
		orgID := seedOrg(t, pg, time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC))
		if tc.sub != "" {
			if _, err := pg.PgW.Exec(t.Context(),
				`insert into billing_subscriptions (currency, id, org_id, plan_slug, price_cents, provider,
				   provider_customer_id, provider_status, provider_sub_id, provider_updated_at, status)
				 values ('USD', $1, $2, $3, 100, 'dodo', 'cus_1', $4, $5, now(), $4)`,
				xid.New().String(), orgID, entitlement.SlugUsage, string(tc.sub), "sub_"+orgID); err != nil {
				t.Fatalf("%s: seed subscription: %v", name, err)
			}
		}
		if tc.yes {
			if _, err := pg.PgW.Exec(t.Context(),
				"insert into billing_entitlements (org_id, plan_slug, domain_names, contract_ends_at) values ($1, 'free', true, $2)",
				orgID, tc.until); err != nil {
				t.Fatalf("%s: seed the yes: %v", name, err)
			}
		}
		names := &fakeNames{has: tc.has}
		srv := newServer(t, pg, !tc.billingOff)
		srv.names = names
		status := getStatus(t, srv, orgID)
		if got := status.GetNamesWithoutPlan(); got != tc.want || !status.HasNamesWithoutPlan() {
			t.Errorf("%s: names_without_plan = %t (set: %t), want %t", name, got, status.HasNamesWithoutPlan(), tc.want)
		}
		if names.asked != tc.asked {
			t.Errorf("%s: looked for names %d times, want %d", name, names.asked, tc.asked)
		}
	}
}

// Whether an org has names is never guessed.
func TestStatusWaitsForTheNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID := seedOrg(t, pg, time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC))
	srv := newServer(t, pg, true)
	srv.names = &fakeNames{err: errors.New("the database is gone")}
	_, err := srv.GetBillingStatus(t.Context(), connect.NewRequest(billingv1.GetBillingStatusRequest_builder{OrgId: &orgID}.Build()))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("GetBillingStatus = %v, want INTERNAL", err)
	}
}
