package selfanalytics

import (
	"strings"
	"testing"
	"time"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

func decimal(x float64) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{DoubleValue: &x}.Build()
}

func TestPayments(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	sub, deal, demoSub := f.newSubscription(org, day(2)), newID(), f.newSubscription(demoOrg, day(2))
	f.exec("update billing_subscriptions set provider_sub_id = 'sub_1' where id = $1", sub)
	// deliver stores a message of the provider about a payment and returns its id.
	deliver := func(eventType, payment string) string {
		id := newID()
		f.exec("insert into billing_webhook_deliveries (provider, webhook_id, event_type, payload) values ('dodo', $1, $2, $3)",
			id, eventType, `{"type":"`+eventType+`","data":{`+payment+`}}`)
		return id
	}
	paid := deliver("payment.succeeded", `"payment_id":"pay_1","subscription_id":"sub_1","created_at":"2026-12-03T00:00:00Z","currency":"USD","total_amount":4720,"tax":720`)
	euros := deliver("payment.succeeded", `"payment_id":"pay_2","subscription_id":"sub_1","created_at":"2026-12-04T00:00:00Z","currency":"EUR","total_amount":4720,"tax":720`)
	untaxed := deliver("payment.succeeded", `"payment_id":"pay_3","subscription_id":"sub_1","created_at":"2026-12-05T00:00:00Z","currency":"USD","total_amount":4720,"tax":null`)
	declined := deliver("payment.failed", `"payment_id":"pay_4","subscription_id":"sub_1","created_at":"2026-12-06T00:00:00Z","currency":"USD","total_amount":1050,"tax":0,"error_code":"card_declined","error_message":"Ada's card was declined."`)
	early := deliver("payment.succeeded", `"payment_id":"pay_5","subscription_id":"`+deal+`","created_at":"2026-12-07T00:00:00Z","currency":"USD","total_amount":100000,"tax":0`)
	deliver("payment.succeeded", `"payment_id":"pay_6","subscription_id":"sub_1","created_at":"2026-12-08T00:00:00Z","currency":"USD","total_amount":0,"tax":null`) // a new card
	deliver("payment.succeeded", `"payment_id":"pay_7","subscription_id":null,"created_at":"2026-12-08T00:00:00Z","currency":"USD","total_amount":4720,"tax":720`)
	deliver("payment.succeeded", `"payment_id":"pay_8","subscription_id":"`+demoSub+`","created_at":"2026-12-08T00:00:00Z","currency":"USD","total_amount":4720,"tax":720`)
	deliver("payment.processing", `"payment_id":"pay_9","subscription_id":"sub_1","created_at":"2026-12-08T00:00:00Z","currency":"USD","total_amount":4720,"tax":720`)
	deliver("refund.succeeded", `"payment_id":"pay_1","subscription_id":"sub_1","created_at":"2026-12-08T00:00:00Z"`)

	s := f.service()
	got := f.tells(s, s.payments, "payment_succeeded "+paid, "payment_succeeded "+euros, "payment_succeeded "+untaxed, "payment_failed "+declined)
	about := func(payment string, more props) props {
		more["paymentId"], more["subscriptionId"], more["planId"], more["planName"], more["workspaceId"] = text(payment), text(sub), text(entitlement.SlugUsage), text("Pay as you go"), text(org)
		return more
	}
	check(t, "paid", got["payment_succeeded "+paid], ada, day(3), about("pay_1", props{"amount": decimal(40), "currency": text("USD")}))
	check(t, "paid in euros", got["payment_succeeded "+euros], ada, day(4), about("pay_2", props{}))
	check(t, "with a tax that nobody knows", got["payment_succeeded "+untaxed], ada, day(5), about("pay_3", props{}))
	check(t, "declined", got["payment_failed "+declined], ada, day(6), about("pay_4", props{"amount": decimal(10.5), "currency": text("USD"), "reason": text("card_declined")}))

	// A payment can arrive before its subscription does. And one that can't be read doesn't hold up the others.
	f.exec("update billing_subscriptions set provider_sub_id = $1, plan_slug = $2 where id = $3", deal, entitlement.SlugCustom, f.newSubscription(f.newOrg(day(1)), day(2)))
	f.exec("insert into org_members (org_id, customer_id, role, create_time) select org_id, $1, $2, $3 from billing_subscriptions where provider_sub_id = $4", ada, admin, day(1), deal)
	odd := deliver("payment.failed", `"payment_id":"pay_10","total_amount":"a lot"`)
	if err := f.service().payments(t.Context()); err == nil || !strings.Contains(err.Error(), "decode payment payload") {
		t.Errorf("the payment in delivery %s can't be read, and the step says %v", odd, err)
	}
	late := f.waiting()["payment_succeeded "+early]
	if p := late.GetCustomProperties(); p["planName"].GetStringValue() != entitlement.CustomDisplayName || p["amount"].GetDoubleValue() != 1000 {
		t.Errorf("got %v, want the deal's payment of 1,000 dollars", late)
	}
}

func TestFreeEvents(t *testing.T) {
	f := newFixture(t)
	now, counted := time.Now(), time.Now().Add(-time.Minute).Truncate(time.Second)
	start, end := coreusage.PeriodFor(now, 1)
	ada, bo, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	optedIn := "update customers set analytics_opt_in_time = $1 where id = $2"
	f.exec(optedIn, start.AddDate(0, 0, -1), ada)
	f.exec(optedIn, start.Add(time.Second), bo) // who can have used up the free events before that
	// used returns an organization of the customer that has sent so many events in its present period, and the event's key.
	used := func(customer string, events int64) (org, key string) {
		org = f.newOrg(day(1))
		f.join(org, customer, admin, day(1))
		f.exec("insert into usage_periods (org_id, period_start, period_end, event_count, usage_computed_at) values ($1, $2, $3, $4, $5)", org, start, end, events, counted)
		return org, "free_events_used_up " + org + "/" + start.Format(time.DateOnly)
	}
	ents := f.entitlements(true)
	// allow gives an organization free events of its own.
	allow := func(org string, events int64) {
		t.Helper()
		until := now.AddDate(0, 1, 0)
		if _, err := ents.SetPlan(t.Context(), org, "test", entitlement.Change{PlanSlug: entitlement.SlugFree, IncludedEvents: &events, ContractEndsAt: &until}); err != nil {
			t.Fatal(err)
		}
	}
	free := entitlement.CurrentPlan().FreeEvents
	up, upKey := used(ada, free)
	paying, payingKey := used(ada, free+1)
	f.newSubscription(paying, day(2))
	fewer, fewerKey := used(ada, 1000)
	allow(fewer, 1000)
	more, _ := used(ada, free)
	allow(more, free+1)
	used(ada, free-1)
	used(bo, free)
	used(demo, free)
	past, _ := used(ada, 0)
	f.exec("insert into usage_periods (org_id, period_start, period_end, event_count) values ($1, $2, $3, $4)", past, day(1).AddDate(0, -3, 0), day(1).AddDate(0, -2, 0), free)
	moved, _ := used(ada, 0) // whose periods began on another day before, so nobody counts this one any more
	f.exec("insert into usage_periods (org_id, period_start, period_end, event_count) values ($1, $2, $3, $4)", moved, now.AddDate(0, 0, -3), now.AddDate(0, 0, 27), free)

	s := f.service()
	if f.tells(s, s.freeEvents); t.Failed() {
		t.Fatal("billing is off, so no organization has a number of free events")
	}
	s = f.service()
	s.ents = ents
	got := f.tells(s, s.freeEvents, upKey, payingKey, fewerKey)
	check(t, "free", got[upKey], ada, counted, props{"workspaceId": text(up), "planId": text("free")})
	check(t, "paying", got[payingKey], ada, counted, props{"workspaceId": text(paying), "planId": text(entitlement.SlugUsage)})
	check(t, "with fewer", got[fewerKey], ada, counted, props{"workspaceId": text(fewer), "planId": text("free")})
}
