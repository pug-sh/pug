package entitlement_test

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"

	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

// An org may add names on its own domains where nobody pays for pug, with a live
// subscription, and while an operator's yes runs.
func TestResolveDomainNames(t *testing.T) {
	failing, ended := liveSub(entitlement.SlugUsage), liveSub(entitlement.SlugUsage)
	failing.Status, ended.Status = corebilling.SubStatusPastDue, corebilling.SubStatusCancelled
	gift := entitlement.Record{Present: true, PlanSlug: entitlement.SlugFree, DomainNames: true}
	overGift, noGift, absent := gift, gift, gift
	overGift.ContractEndsAt, noGift.DomainNames, absent.Present = later, false, false
	deal := entitlement.Record{
		Present: true, PlanSlug: entitlement.SlugCustom, BasePlanSlug: entitlement.SlugUsage, ProviderProductID: "prod_deal",
	}
	dealWithGift := deal
	dealWithGift.DomainNames = true

	for name, tc := range map[string]struct {
		rec  entitlement.Record
		sub  *entitlement.Subscription
		cfg  corebilling.Config
		want bool
	}{
		"billing off":                                {cfg: billingOff, want: true},
		"billing off, a gift that ended":             {rec: overGift, cfg: billingOff, want: true},
		"no subscription":                            {cfg: billingOn},
		"a subscription":                             {sub: liveSub(entitlement.SlugUsage), cfg: billingOn, want: true},
		"a subscription whose card fails":            {sub: failing, cfg: billingOn, want: true},
		"a subscription that ended":                  {sub: ended, cfg: billingOn},
		"a subscription to a plan pug no longer has": {sub: liveSub("usage-1999-01"), cfg: billingOn, want: true},
		"a deal":                                {rec: deal, sub: liveSub(entitlement.SlugCustom), cfg: billingOn, want: true},
		"a deal not bought yet":                 {rec: dealWithGift, cfg: billingOn},
		"a gift":                                {rec: gift, cfg: billingOn, want: true},
		"a gift that ended":                     {rec: overGift, cfg: billingOn},
		"a gift that ended, and a subscription": {rec: overGift, sub: liveSub(entitlement.SlugUsage), cfg: billingOn, want: true},
		"a row without a yes":                   {rec: noGift, cfg: billingOn},
		"an absent row":                         {rec: absent, cfg: billingOn},
	} {
		if got := entitlement.Resolve(created, tc.rec, tc.sub, later, tc.cfg).DomainNames; got != tc.want {
			t.Errorf("%s: names allowed = %t, want %t", name, got, tc.want)
		}
	}
}

// What a later `pug billing set` leaves of the yes: as much as of a gift's other terms.
func TestSetPlanKeepsTheYesToNamesWhileTheGiftRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	yes, no, product, none, until := true, false, "prod_acme", "", time.Now().AddDate(0, 2, 0)
	for _, step := range []struct {
		name   string
		change entitlement.Change
		want   bool
	}{
		{"free", entitlement.Change{PlanSlug: entitlement.SlugFree}, false},
		{"a gift", entitlement.Change{PlanSlug: entitlement.SlugFree, DomainNames: &yes}, true},
		{"an end for it", entitlement.Change{PlanSlug: entitlement.SlugFree, ContractEndsAt: &until}, true},
		{"a no", entitlement.Change{PlanSlug: entitlement.SlugFree, ContractEndsAt: &until, DomainNames: &no}, false},
		{"a deal", entitlement.Change{PlanSlug: entitlement.SlugCustom, ProviderProductID: &product, DomainNames: &yes}, true},
		{"its renewal", entitlement.Change{PlanSlug: entitlement.SlugCustom}, true},
		{"free again", entitlement.Change{PlanSlug: entitlement.SlugFree, ProviderProductID: &none}, false},
	} {
		rec, err := f.svc.SetPlan(t.Context(), f.orgID, actor, step.change)
		if err != nil {
			t.Fatalf("%s: SetPlan: %v", step.name, err)
		}
		if rec.DomainNames != step.want {
			t.Errorf("%s: the yes is %t, want %t", step.name, rec.DomainNames, step.want)
		}
	}
}

func TestTheYesToNamesIsStoredClearedAndInTheHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f, yes := newFixture(t), true
	allowed := func() bool {
		t.Helper()
		ent, err := f.svc.GetEntitlement(t.Context(), f.orgID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return ent.DomainNames
	}
	if allowed() {
		t.Error("an org without a subscription may add names before anybody said yes")
	}
	if _, err := f.svc.SetPlan(t.Context(), f.orgID, actor, entitlement.Change{PlanSlug: entitlement.SlugFree, DomainNames: &yes}); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.svc.StoredRecord(t.Context(), f.orgID); err != nil || !rec.DomainNames || !allowed() {
		t.Errorf("after the yes: stored %t, %v, allowed %t; want both", rec.DomainNames, err, allowed())
	}
	if err := f.svc.Clear(t.Context(), f.orgID, actor); err != nil {
		t.Fatal(err)
	}
	if allowed() {
		t.Error("the org may still add names after the clear")
	}
	history, err := f.svc.History(t.Context(), f.orgID)
	if err != nil || len(history) != 2 || history[0].Record.Present || history[0].Record.DomainNames || !history[1].Record.DomainNames {
		t.Errorf("the history is %+v, %v; want the clear before the yes", history, err)
	}
}

// A clear's snapshot says that the org has nothing of its own, so it can't say yes.
func TestAClearedSnapshotHoldsNoYesToNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	_, err := f.pg.PgW.Exec(t.Context(),
		"insert into billing_entitlement_history (actor, id, org_id, domain_names) values ($1, $2, $3, true)",
		actor, xid.New().String(), f.orgID)
	if refused, ok := errors.AsType[*pgconn.PgError](err); !ok || refused.ConstraintName != "billing_entitlement_history_deletion_is_empty" {
		t.Errorf("a clear that keeps the yes: %v, want billing_entitlement_history_deletion_is_empty to refuse it", err)
	}
}
