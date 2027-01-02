package billing

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/apperr"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/billing/meter"
	"github.com/pug-sh/pug/internal/core/billing/subscription"
	billingv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/billing/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
)

// Every handler would nil-panic on the first call; failing here names it.
func TestNewServerRejectsANilService(t *testing.T) {
	entitlements, err := entitlement.NewService(nil, nil, corebilling.Config{})
	if err != nil {
		t.Fatalf("new entitlement service: %v", err)
	}
	subscriptions, meters := subscription.NewService(nil, nil, nil, entitlements), meter.NewReader(nil)
	for want, start := range map[string]func(){
		"subscription service is nil": func() { NewServer(nil, meters, &fakeNames{}, nil) },
		"meter reader is nil":         func() { NewServer(subscriptions, nil, &fakeNames{}, nil) },
		"names are nil":               func() { NewServer(subscriptions, meters, nil, nil) },
	} {
		func() {
			defer func() {
				if msg, _ := recover().(string); !strings.Contains(msg, want) {
					t.Errorf("panic = %q, want it to say that the %s: every RPC on that server would panic", msg, want)
				}
			}()
			start()
		}()
	}
}

// The status read and the buy button must answer to one billing switch, so the
// handler's entitlement service is the one the subscription service was built over.
func TestNewServerReadsEntitlementsOffTheSubscriptionService(t *testing.T) {
	// Construction never touches the pools, so no database is needed.
	entitlements, err := entitlement.NewService(nil, nil, corebilling.Config{Enabled: true})
	if err != nil {
		t.Fatalf("new entitlement service: %v", err)
	}
	if got := NewServer(subscription.NewService(nil, nil, nil, entitlements), meter.NewReader(nil), &fakeNames{}, nil).entitlements; got != entitlements {
		t.Error("the handler holds an entitlement service the subscription service was not built over")
	}
}

// A caller that has gone away must not start a provider or database call.
func TestEveryRPCRefusesACancelledContext(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	srv := newPayingServer(t, pg, true)
	orgID := seedOrg(t, pg, time.Now().AddDate(0, -6, 0))

	ctx, cancel := context.WithCancel(buyerCtx(t))
	cancel()

	slug := entitlement.SlugUsage
	sessionID := checkoutSessionID
	calls := map[string]func() error{
		"GetBillingStatus": func() error {
			_, err := srv.GetBillingStatus(ctx, connect.NewRequest(billingv1.GetBillingStatusRequest_builder{OrgId: &orgID}.Build()))
			return err
		},
		"CreateCheckoutSession": func() error {
			_, err := srv.CreateCheckoutSession(ctx, connect.NewRequest(
				billingv1.CreateCheckoutSessionRequest_builder{OrgId: &orgID, PlanSlug: &slug}.Build()))
			return err
		},
		"ConfirmCheckout": func() error {
			_, err := srv.ConfirmCheckout(ctx, connect.NewRequest(
				billingv1.ConfirmCheckoutRequest_builder{OrgId: &orgID, SessionId: &sessionID}.Build()))
			return err
		},
		"CreatePortalSession": func() error {
			_, err := srv.CreatePortalSession(ctx, connect.NewRequest(
				billingv1.CreatePortalSessionRequest_builder{OrgId: &orgID}.Build()))
			return err
		},
		"ListPlans": func() error {
			_, err := srv.ListPlans(ctx, connect.NewRequest(billingv1.ListPlansRequest_builder{OrgId: &orgID}.Build()))
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if err == nil {
				t.Fatal("a cancelled request was served")
			}
			if got := connect.CodeOf(err); got != connect.CodeCanceled {
				t.Errorf("code = %s, want CANCELED", got)
			}
		})
	}
}

// It reads the org's own row for the negotiated tier, so a missing org is a 404
// rather than an empty catalog.
func TestListPlansReportsAnUnknownOrg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	srv := newPayingServer(t, pg, true)

	unknown := xid.New().String()
	_, err := srv.ListPlans(t.Context(), connect.NewRequest(billingv1.ListPlansRequest_builder{OrgId: &unknown}.Build()))
	ae := appErr(t, err)
	if ae.Code() != connect.CodeNotFound || ae.Reason() != apperr.ReasonOrgNotFound {
		t.Errorf("err = %s/%s, want NotFound/%s", ae.Code(), ae.Reason(), apperr.ReasonOrgNotFound)
	}
}

// What a deletion racing an open billing tab produces.
func TestSessionPathsReportAnUnknownOrg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	srv := newPayingServer(t, pg, true)
	unknown := xid.New().String()

	if _, err := checkout(t, srv, unknown, entitlement.SlugUsage); err == nil {
		t.Error("CreateCheckoutSession opened a checkout for an org that does not exist")
	} else if ae := appErr(t, err); ae.Code() != connect.CodeNotFound {
		t.Errorf("CreateCheckoutSession code = %s, want NotFound", ae.Code())
	}

	_, err := srv.CreatePortalSession(t.Context(), connect.NewRequest(
		billingv1.CreatePortalSessionRequest_builder{OrgId: &unknown}.Build()))
	if err == nil {
		t.Fatal("CreatePortalSession opened a portal for an org that does not exist")
	}
	// No subscription row means no customer, which is what the read finds first.
	if ae := appErr(t, err); ae.Code() != connect.CodeFailedPrecondition {
		t.Errorf("CreatePortalSession code = %s, want FailedPrecondition", ae.Code())
	}
}

// Absent unless a deal is stored, never a zero timestamp.
func TestGetBillingStatusCarriesTheContractEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	srv := newServer(t, pg, true)
	orgID := seedOrg(t, pg, time.Now().AddDate(0, -6, 0))

	if before := getStatus(t, srv, orgID); before.GetContractEndsAt() != nil {
		t.Errorf("contract_ends_at = %s with no deal stored, want absent", before.GetContractEndsAt().AsTime())
	}

	ends := time.Now().AddDate(1, 0, 0).UTC().Truncate(time.Second)
	if _, err := srv.entitlements.SetPlan(t.Context(), orgID, "tester@localhost", entitlement.Change{
		PlanSlug:       entitlement.SlugFree,
		ContractEndsAt: &ends,
	}); err != nil {
		t.Fatalf("SetPlan: %v", err)
	}

	after := getStatus(t, srv, orgID)
	if after.GetContractEndsAt() == nil {
		t.Fatal("contract_ends_at is absent for an org holding a dated deal")
	}
	if got := after.GetContractEndsAt().AsTime(); !got.Equal(ends) {
		t.Errorf("contract_ends_at = %s, want %s", got, ends)
	}
}

// A status the resolver does not produce today must not reach the wire as
// whichever enum happens to be zero.
func TestStatusToRPCFallsThroughToUnspecified(t *testing.T) {
	if got := statusToRPC("some_status_added_later"); got != billingv1.BillingStatus_BILLING_STATUS_UNSPECIFIED {
		t.Errorf("an unmapped status = %s, want UNSPECIFIED", got)
	}
}
