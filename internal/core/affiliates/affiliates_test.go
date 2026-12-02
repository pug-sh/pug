package affiliates_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/affiliates"
	"github.com/pug-sh/pug/internal/deps/endorsely"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const provider = "dodo"

var referralAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type fakeEndorsely struct {
	calls  []endorsely.Referral
	answer func(endorsely.Referral) (endorsely.Conversion, error)
}

func (f *fakeEndorsely) Refer(_ context.Context, r endorsely.Referral) (endorsely.Conversion, error) {
	f.calls = append(f.calls, r)
	if f.answer != nil {
		return f.answer(r)
	}
	commission := r.AmountCents / 5
	return endorsely.Conversion{ID: "conv_" + r.CustomerID, CommissionCents: &commission}, nil
}

func (f *fakeEndorsely) payments() []endorsely.Referral {
	var out []endorsely.Referral
	for _, c := range f.calls {
		if c.AmountCents != 0 {
			out = append(out, c)
		}
	}
	return out
}

func refused(status int) error {
	return errors.Join(endorsely.ErrRefused, &endorsely.Error{Status: status, Message: "Invalid referral ID provided"})
}

func notRecorded(status int) error {
	return errors.Join(endorsely.ErrNotRecorded, &endorsely.Error{Status: status, Message: "try later"})
}

func rateLimited() error {
	return errors.Join(endorsely.ErrRateLimited, &endorsely.Error{Status: 429, Message: "Too Many Requests"})
}

// fakeDodo answers as Dodo does: only a subscription's succeeded payments created
// at or after since.
type fakeDodo struct {
	bySub  map[string][]affiliates.Payment
	sinces []time.Time
}

func (f *fakeDodo) SucceededPaymentIDs(_ context.Context, sub string, since time.Time) ([]string, error) {
	f.sinces = append(f.sinces, since)
	var ids []string
	for _, p := range f.bySub[sub] {
		if !p.PaidAt.Before(since) {
			ids = append(ids, p.ID)
		}
	}
	return ids, nil
}

func (f *fakeDodo) FetchPayment(_ context.Context, id string) (affiliates.Payment, error) {
	for _, ps := range f.bySub {
		for _, p := range ps {
			if p.ID == id {
				return p, nil
			}
		}
	}
	return affiliates.Payment{}, errors.New("no such payment")
}

func usd(id string, at time.Time, total, tax int64) affiliates.Payment {
	return affiliates.Payment{ID: id, PaidAt: at, Currency: "USD", Total: total, Tax: tax}
}

func seedOrg(t *testing.T, pgW *pgxpool.Pool) (orgID, customerID string) {
	t.Helper()
	w := dbwrite.New(pgW)
	org, err := w.CreateOrg(t.Context(), dbwrite.CreateOrgParams{ID: xid.New().String(), DisplayName: "acme-" + xid.New().String()})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	customerID = xid.New().String()
	if _, err := w.CreateCustomer(t.Context(), dbwrite.CreateCustomerParams{ID: customerID, Email: customerID + "@example.com"}); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	return org.ID, customerID
}

func seedReferral(t *testing.T, pgW *pgxpool.Pool, orgID, customerID, referral string) {
	t.Helper()
	if err := affiliates.StoreInTx(t.Context(), dbwrite.New(pgW), orgID, customerID, referral); err != nil {
		t.Fatalf("store referral: %v", err)
	}
	if _, err := pgW.Exec(t.Context(), `update affiliate_referrals set create_time = $1 where org_id = $2`, referralAt, orgID); err != nil {
		t.Fatalf("date referral: %v", err)
	}
}

func seedSubscription(t *testing.T, pgW *pgxpool.Pool, orgID, subID string) {
	t.Helper()
	if _, err := pgW.Exec(t.Context(),
		`insert into billing_subscriptions (currency, id, org_id, plan_slug, price_cents, provider,
		   provider_customer_id, provider_status, provider_sub_id, provider_updated_at, status)
		 values ('USD', $1, $2, 'usage-2026-10', 100, $3, 'cus_1', 'cancelled', $4, now(), 'cancelled')`,
		xid.New().String(), orgID, provider, subID); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
}

func paymentStates(t *testing.T, pgW *pgxpool.Pool, orgID string) map[string]dbread.AffiliatePayment {
	t.Helper()
	rows, err := dbread.New(pgW).ListAffiliatePaymentsByOrgID(t.Context(), orgID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]dbread.AffiliatePayment{}
	for _, r := range rows {
		out[r.ProviderPaymentID] = r
	}
	return out
}

func TestReferralTakesOnlyAReferralShapedValueWhileOn(t *testing.T) {
	on := affiliates.NewService(nil)
	for raw, want := range map[string]string{
		"5d192f04-08d3-42b3-aa32-64466dcf9678": "5d192f04-08d3-42b3-aa32-64466dcf9678",
		"ref_abc123":                           "ref_abc123",
		"":                                     "",
		"has space":                            "",
		"semi;colon":                           "",
		strings.Repeat("a", 65):                "",
	} {
		if got := on.Referral(raw); got != want {
			t.Errorf("Referral(%q) = %q, want %q", raw, got, want)
		}
	}
	var off *affiliates.Service
	if got := off.Referral("ref_abc123"); got != "" {
		t.Errorf("off: Referral = %q, want empty", got)
	}
}

func TestAttributeAtCheckoutKeepsTheFirstAndSkipsSubscribers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	svc := affiliates.NewService(pg.PgW)
	r := dbread.New(pg.PgW)

	orgID, customerID := seedOrg(t, pg.PgW)
	var off *affiliates.Service
	off.AttributeAtCheckout(t.Context(), orgID, customerID, "ref-off")
	if _, err := r.GetAffiliateReferralByOrgID(t.Context(), orgID); err == nil {
		t.Fatal("the program off stored a referral")
	}

	svc.AttributeAtCheckout(t.Context(), orgID, customerID, "not a referral")
	svc.AttributeAtCheckout(t.Context(), orgID, customerID, "ref-first")
	svc.AttributeAtCheckout(t.Context(), orgID, customerID, "ref-second")
	got, err := r.GetAffiliateReferralByOrgID(t.Context(), orgID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReferralID != "ref-first" || got.Source != affiliates.SourceCheckout || got.CustomerID.String != customerID {
		t.Errorf("referral = %+v, want ref-first from checkout by %s", got, customerID)
	}

	subscriber, customerID := seedOrg(t, pg.PgW)
	seedSubscription(t, pg.PgW, subscriber, "sub_old")
	svc.AttributeAtCheckout(t.Context(), subscriber, customerID, "ref-late")
	if _, err := r.GetAffiliateReferralByOrgID(t.Context(), subscriber); err == nil {
		t.Error("an org that has had a subscription took a referral")
	}
}

func TestPassReportsEachLeadAndPaymentOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	seedSubscription(t, pg.PgW, orgID, "sub_b")
	dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{
		"sub_a": {
			usd("pay_before", referralAt.Add(-time.Hour), 9900, 0),
			usd("pay_1", referralAt.Add(time.Hour), 4720, 720),
			{ID: "pay_eur", PaidAt: referralAt.Add(2 * time.Hour), Currency: "EUR", Total: 5000},
			usd("pay_zero", referralAt.Add(3*time.Hour), 0, 0),
		},
		"sub_b": {usd("pay_2", referralAt.Add(48*time.Hour), 2000, 0)},
	}}
	end := &fakeEndorsely{}
	pass := affiliates.NewPass(pg.PgW, end, dodo, provider)

	rep, err := pass.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rep.LeadsSent != 1 || rep.PaymentsSent != 2 || rep.PaymentsSkipped != 2 {
		t.Errorf("report = %+v", rep)
	}
	if len(end.calls) != 3 || end.calls[0].AmountCents != 0 || end.calls[0].ReferralID != "ref-a" || end.calls[0].CustomerID != orgID {
		t.Fatalf("calls = %+v, want the lead for %s first", end.calls, orgID)
	}
	if p := end.calls[1]; p.AmountCents != 4000 || p.CustomerID != orgID {
		t.Errorf("payment call = %+v, want 4000 cents before tax", p)
	}
	if len(dodo.sinces) != 2 || !dodo.sinces[0].Equal(referralAt) || !dodo.sinces[1].Equal(referralAt) {
		t.Errorf("payments listed since %v, want the referral's time %v for each subscription", dodo.sinces, referralAt)
	}

	states := paymentStates(t, pg.PgW, orgID)
	if p := states["pay_1"]; p.State != affiliates.StateSent || p.EndorselyID.String != "conv_"+orgID || p.CommissionCents.Int64 != 800 {
		t.Errorf("pay_1 = %+v", p)
	}
	if p := states["pay_2"]; p.State != affiliates.StateSent || p.AmountCents != 2000 {
		t.Errorf("pay_2 of the second subscription = %+v", p)
	}
	for _, id := range []string{"pay_eur", "pay_zero"} {
		if states[id].State != affiliates.StateSkipped {
			t.Errorf("%s state = %q, want skipped", id, states[id].State)
		}
	}
	if _, ok := states["pay_before"]; ok {
		t.Error("a payment from before the referral was considered")
	}

	if _, err := pass.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(end.calls) != 3 {
		t.Errorf("a second pass made %d more calls, want none", len(end.calls)-3)
	}
}

func TestPassClaimsAPaymentBeforeTheCall(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{"sub_a": {usd("pay_1", referralAt.Add(time.Hour), 2000, 0)}}}
	end := &fakeEndorsely{answer: func(r endorsely.Referral) (endorsely.Conversion, error) {
		// Read on another connection, which sees only a committed claim.
		if got := paymentStates(t, pg.PgW, orgID)["pay_1"].State; r.AmountCents != 0 && got != affiliates.StateSending {
			t.Errorf("during the call pay_1 is %q, want a committed %q claim", got, affiliates.StateSending)
		}
		return endorsely.Conversion{}, nil
	}}

	if _, err := affiliates.NewPass(pg.PgW, end, dodo, provider).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(end.payments()) != 1 {
		t.Errorf("%d payment calls, want 1", len(end.payments()))
	}
}

func TestPassGoesPastAnUnconfirmedLead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	stuck, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, stuck, customerID, "ref-stuck")
	if _, err := pg.PgW.Exec(t.Context(), `update affiliate_referrals set create_time = $1 where org_id = $2`, referralAt.Add(-time.Hour), stuck); err != nil {
		t.Fatal(err)
	}
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{"sub_a": {usd("pay_1", referralAt.Add(time.Hour), 2000, 0)}}}
	end := &fakeEndorsely{answer: func(r endorsely.Referral) (endorsely.Conversion, error) {
		if r.CustomerID == stuck {
			return endorsely.Conversion{}, &endorsely.Error{Status: 502, Message: "bad gateway"}
		}
		return endorsely.Conversion{}, nil
	}}
	pass := affiliates.NewPass(pg.PgW, end, dodo, provider)

	rep, err := pass.Run(t.Context())
	if err == nil || rep.LeadsUnknown != 1 || rep.LeadsSent != 1 || rep.PaymentsSent != 1 {
		t.Fatalf("Run = %+v, %v; want the newer lead and its payment sent, and a failure", rep, err)
	}
	end.answer = nil
	if rep, err := pass.Run(t.Context()); err != nil || rep.LeadsSent != 1 {
		t.Errorf("Run = %+v, %v; want the unconfirmed lead sent again", rep, err)
	}
}

func TestPassStopsAtALeadEndorselyCannotTakeNow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, tc := range []struct {
		name    string
		answer  error
		wantErr bool
	}{
		{"wrong secret", notRecorded(401), true},
		{"rate limited", rateLimited(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg := testutil.SetupPostgres(t)
			for _, referral := range []string{"ref-a", "ref-b"} {
				orgID, customerID := seedOrg(t, pg.PgW)
				seedReferral(t, pg.PgW, orgID, customerID, referral)
			}
			end := &fakeEndorsely{answer: func(endorsely.Referral) (endorsely.Conversion, error) {
				return endorsely.Conversion{}, tc.answer
			}}
			pass := affiliates.NewPass(pg.PgW, end, &fakeDodo{}, provider)

			if _, err := pass.Run(t.Context()); (err != nil) != tc.wantErr {
				t.Fatalf("Run err = %v, want an error: %v", err, tc.wantErr)
			}
			if len(end.calls) != 1 {
				t.Fatalf("%d calls, want the pass stopped at the first", len(end.calls))
			}
			end.answer = nil
			if rep, err := pass.Run(t.Context()); err != nil || rep.LeadsSent != 2 {
				t.Errorf("Run = %+v, %v; want both leads sent next pass", rep, err)
			}
		})
	}
}

func TestPassSendsNoPaymentAfterARefusedLeadUntilRetried(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-gone")
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{"sub_a": {usd("pay_1", referralAt.Add(time.Hour), 2000, 0)}}}
	end := &fakeEndorsely{answer: func(endorsely.Referral) (endorsely.Conversion, error) { return endorsely.Conversion{}, refused(404) }}

	rep, err := affiliates.NewPass(pg.PgW, end, dodo, provider).Run(t.Context())
	if err == nil || rep.LeadsRefused != 1 {
		t.Fatalf("Run = %+v, %v; want the refusal to fail the pass", rep, err)
	}
	if rep, err := affiliates.NewPass(pg.PgW, end, dodo, provider).Run(t.Context()); err != nil || len(end.calls) != 1 {
		t.Fatalf("next Run = %+v, %v after %d calls; want a quiet pass that sends nothing until retry", rep, err, len(end.calls))
	}
	if len(end.payments()) != 0 || len(dodo.sinces) != 0 {
		t.Error("payments were read or sent for a refused lead")
	}
	ref, err := dbread.New(pg.PgW).GetAffiliateReferralByOrgID(t.Context(), orgID)
	if err != nil || !strings.Contains(ref.LeadError.String, "Invalid referral ID") {
		t.Errorf("lead_error = %q, %v", ref.LeadError.String, err)
	}

	retry := func(wantLeads, wantPayments int64) {
		t.Helper()
		if leads, payments, err := affiliates.RetryRefused(t.Context(), pg.PgW); err != nil || leads != wantLeads || payments != wantPayments {
			t.Fatalf("RetryRefused = %d leads, %d payments, %v; want %d, %d", leads, payments, err, wantLeads, wantPayments)
		}
	}
	retry(1, 0)
	end.answer = func(r endorsely.Referral) (endorsely.Conversion, error) {
		if r.AmountCents == 0 {
			return endorsely.Conversion{}, nil
		}
		return endorsely.Conversion{}, refused(400)
	}
	if rep, err := affiliates.NewPass(pg.PgW, end, dodo, provider).Run(t.Context()); err == nil || rep.LeadsSent != 1 || rep.PaymentsRefused != 1 {
		t.Fatalf("Run after the retry = %+v, %v; want the lead sent and the refused payment failing the pass", rep, err)
	}
	retry(0, 1)
	end.answer = nil
	if _, err := affiliates.NewPass(pg.PgW, end, dodo, provider).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := paymentStates(t, pg.PgW, orgID)["pay_1"].State; got != affiliates.StateSent {
		t.Errorf("pay_1 = %q after its retry, want sent", got)
	}
}

func TestPassSendsAnUnrecordedPaymentAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, tc := range []struct {
		name    string
		answer  error
		wantErr bool
	}{
		{"wrong secret", notRecorded(401), true},
		{"rate limited", rateLimited(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg := testutil.SetupPostgres(t)
			orgID, customerID := seedOrg(t, pg.PgW)
			seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
			seedSubscription(t, pg.PgW, orgID, "sub_a")
			dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{"sub_a": {usd("pay_1", referralAt.Add(time.Hour), 2000, 0)}}}
			end := &fakeEndorsely{answer: func(r endorsely.Referral) (endorsely.Conversion, error) {
				if r.AmountCents == 0 {
					return endorsely.Conversion{}, nil
				}
				return endorsely.Conversion{}, tc.answer
			}}
			pass := affiliates.NewPass(pg.PgW, end, dodo, provider)

			if _, err := pass.Run(t.Context()); (err != nil) != tc.wantErr {
				t.Fatalf("Run err = %v, want an error: %v", err, tc.wantErr)
			}
			if states := paymentStates(t, pg.PgW, orgID); len(states) != 0 {
				t.Fatalf("payments = %+v, want the claim released", states)
			}

			end.answer = nil
			if _, err := pass.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := paymentStates(t, pg.PgW, orgID)["pay_1"].State; got != affiliates.StateSent || len(end.payments()) != 2 {
				t.Errorf("pay_1 = %q after %d sends, want sent on the second", got, len(end.payments()))
			}
		})
	}
}

func TestPassHoldsAnUnknownPaymentForAnOperator(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	dodo := &fakeDodo{bySub: map[string][]affiliates.Payment{"sub_a": {
		usd("pay_1", referralAt.Add(time.Hour), 2000, 0),
		usd("pay_2", referralAt.Add(2*time.Hour), 3000, 0),
	}}}
	end := &fakeEndorsely{answer: func(r endorsely.Referral) (endorsely.Conversion, error) {
		if r.AmountCents == 0 {
			return endorsely.Conversion{}, nil
		}
		return endorsely.Conversion{}, &endorsely.Error{Status: 502, Message: "bad gateway"}
	}}
	pass := affiliates.NewPass(pg.PgW, end, dodo, provider)

	if rep, err := pass.Run(t.Context()); err == nil || rep.Unknown != 1 {
		t.Fatalf("Run = %+v, %v; want a failure that counts the payment it left unknown", rep, err)
	}
	states := paymentStates(t, pg.PgW, orgID)
	if states["pay_1"].State != affiliates.StateUnknown || len(states) != 1 {
		t.Fatalf("payments = %+v, want pay_1 unknown and pay_2 untouched", states)
	}

	end.answer = nil
	rep, err := pass.Run(t.Context())
	if err == nil || rep.Unknown != 1 {
		t.Fatalf("Run = %+v, %v; want a failure while pay_1 is unknown", rep, err)
	}
	if len(end.payments()) != 1 {
		t.Fatalf("%d payment calls, want none while one is unknown", len(end.payments())-1)
	}

	if _, err := affiliates.Resolve(t.Context(), pg.PgW, "pay_404", false, "op"); !errors.Is(err, affiliates.ErrPaymentNotFound) {
		t.Errorf("Resolve(unknown id) = %v", err)
	}
	if _, err := affiliates.Resolve(t.Context(), pg.PgW, "pay_1", false, "op/checked"); err != nil {
		t.Fatal(err)
	}
	if p := paymentStates(t, pg.PgW, orgID)["pay_1"]; p.State != affiliates.StateReleased || p.ResolvedBy.String != "op/checked" {
		t.Fatalf("pay_1 after the release = %+v", p)
	}
	if _, err := pass.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	states = paymentStates(t, pg.PgW, orgID)
	if states["pay_1"].State != affiliates.StateSent || states["pay_2"].State != affiliates.StateSent {
		t.Errorf("payments = %+v, want both sent after the release", states)
	}
	if by := states["pay_1"].ResolvedBy.String; by != "op/checked" {
		t.Errorf("pay_1 resolved_by = %q after its send, want the actor kept", by)
	}
	if len(end.payments()) != 3 {
		t.Errorf("%d payment calls, want pay_1 sent once more after its release", len(end.payments()))
	}
	if _, err := affiliates.Resolve(t.Context(), pg.PgW, "pay_1", true, "op"); !errors.Is(err, affiliates.ErrPaymentNotUnknown) {
		t.Errorf("Resolve(sent payment) = %v", err)
	}
}

func TestPassMarksAPaymentLeftMidCallUnknown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	if _, err := dbwrite.New(pg.PgW).CreateAffiliatePayment(t.Context(), dbwrite.CreateAffiliatePaymentParams{
		AmountCents: 2000, Currency: "USD", OrgID: orgID, PaidAt: timestamptz(referralAt),
		Provider: provider, ProviderPaymentID: "pay_1", ReferralID: "ref-a", State: affiliates.StateSending,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := affiliates.NewPass(pg.PgW, &fakeEndorsely{}, &fakeDodo{}, provider).Run(t.Context()); err == nil {
		t.Fatal("want a failure while a payment is unknown")
	}
	if got := paymentStates(t, pg.PgW, orgID)["pay_1"].State; got != affiliates.StateUnknown {
		t.Errorf("state = %q, want unknown", got)
	}
	if _, err := affiliates.Resolve(t.Context(), pg.PgW, "pay_1", true, "op/found"); err != nil {
		t.Fatal(err)
	}
	if p := paymentStates(t, pg.PgW, orgID)["pay_1"]; p.State != affiliates.StateSent || p.ResolvedBy.String != "op/found" {
		t.Errorf("after resolve = %+v, want sent by op/found", p)
	}
}

func TestPassWithoutAProviderFailsOnceAReferredOrgSubscribes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	orgID, customerID := seedOrg(t, pg.PgW)
	seedReferral(t, pg.PgW, orgID, customerID, "ref-a")
	end := &fakeEndorsely{}
	pass := affiliates.NewPass(pg.PgW, end, nil, "")

	if rep, err := pass.Run(t.Context()); err != nil || rep.LeadsSent != 1 {
		t.Fatalf("Run = %+v, %v; want the lead sent", rep, err)
	}
	seedSubscription(t, pg.PgW, orgID, "sub_a")
	if _, err := pass.Run(t.Context()); err == nil {
		t.Error("a referred org's payments went unread without failing the pass")
	}
	if len(end.calls) != 1 {
		t.Errorf("%d calls, want only the lead", len(end.calls))
	}
}

func timestamptz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func TestMigration031RoundTrips(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	tables := func() int {
		t.Helper()
		var n int
		if err := pg.PgW.QueryRow(t.Context(),
			`select count(*) from information_schema.tables
			 where table_name in ('affiliate_referrals', 'affiliate_payments')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := tables(); n != 2 {
		t.Fatalf("031 made %d of its 2 tables", n)
	}
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(t.Context(), 30); err != nil {
		t.Fatalf("migrate down to 030: %v", err)
	}
	if n := tables(); n != 0 {
		t.Fatalf("031's down left %d tables behind", n)
	}
	if _, err := migrations.UpTo(t.Context(), 31); err != nil {
		t.Fatalf("migrate up to 031: %v", err)
	}
	if n := tables(); n != 2 {
		t.Fatalf("031 made %d of its 2 tables on the way back up", n)
	}
}
