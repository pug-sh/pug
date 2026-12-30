package seed

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/crawler"
)

// TestSessionAutoPropertyCoverage looks for the auto properties that the boards split by in every event of a visitor or a robot.
func TestSessionAutoPropertyCoverage(t *testing.T) {
	for _, e := range shopEvents(t).Events {
		if e.Kind == crawler.EventKind {
			continue
		}
		a := e.AutoProperties
		for _, key := range []string{"$platform", "$os", "$country", "$city", "$latitude", "$longitude", "$bot_score", "$mobile"} {
			if _, ok := a[key]; !ok {
				t.Fatalf("event %s missing %s: %v", e.Kind, key, a)
			}
		}
		if a["$platform"] != "web" {
			if _, ok := a["$device"]; !ok {
				t.Fatalf("app event %s missing $device", e.Kind)
			}
			if a["$mobile"] != true {
				t.Fatalf("app event %s has $mobile=%v, want true", e.Kind, a["$mobile"])
			}
			if _, ok := a["$appVersion"]; !ok {
				t.Fatalf("app event %s missing $appVersion", e.Kind)
			}
			continue
		}
		if _, ok := a["$url"]; !ok {
			t.Fatalf("web event %s missing $url", e.Kind)
		}
		if _, ok := a["$browser"]; !ok && strings.HasPrefix(e.DistinctID, "user-") {
			t.Fatalf("human web event %s missing $browser", e.Kind)
		}
	}
}

// TestSessionFunnelCoherence adds up what goes into each cart: an order costs that, less the coupon.
func TestSessionFunnelCoherence(t *testing.T) {
	type funnel struct{ cart, discount float64 }
	funnels, checked := map[string]*funnel{}, 0
	for _, e := range shopEvents(t).Events {
		f, c := funnels[e.SessionID], e.CustomProperties
		if f == nil {
			f = &funnel{}
			funnels[e.SessionID] = f
		}
		switch e.Kind {
		case "add_to_cart":
			f.cart += c["price"].(float64) * float64(c["quantity"].(int))
		case "coupon_applied":
			f.discount = c["discountAmount"].(float64)
		case "purchase":
			// Only check funnels that passed through an explicit add_to_cart
			// (recovery journeys build their cart implicitly).
			if f.cart == 0 {
				continue
			}
			checked++
			if got, want := c["amount"].(float64), max(f.cart-f.discount, 0.99); math.Abs(got-want) > 0.01 {
				t.Fatalf("purchase amount %v, want %v (cart %v - discount %v)", got, want, f.cart, f.discount)
			}
			if c["currency"] != "USD" {
				t.Fatalf("purchase currency %v, want USD", c["currency"])
			}
		}
	}
	if checked == 0 {
		t.Fatal("nobody ordered what they put in their cart")
	}
}

// TestUserMemoryCausality pins the load-bearing invariant of the cross-session
// memory helpers: a remembered entry is released only to a session that
// postdates it. This is what stops out-of-order batch generation from producing
// a refund that predates its order or a conversion before its trial. The
// existing continuity test only consumes in-order, so it never exercises the
// guard these helpers exist for.
func TestUserMemoryCausality(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	m := &userMemory{}
	m.rememberOrder(pastOrder{id: "ord-1", amount: 10, t: t0})
	if _, ok := m.takeOrderBefore(t0.Add(-time.Hour)); ok {
		t.Error("takeOrderBefore released an order that postdates the cutoff")
	}
	if got, ok := m.takeOrderBefore(t0.Add(time.Hour)); !ok || got.id != "ord-1" {
		t.Errorf("takeOrderBefore = %+v, %v; want ord-1, true", got, ok)
	}

	m = &userMemory{}
	m.rememberAbandonedCart([]cartLine{{p: catalog[0], qty: 1}}, t0)
	if _, ok := m.takeAbandonedCartBefore(t0.Add(-time.Hour)); ok {
		t.Error("takeAbandonedCartBefore released a cart that postdates the cutoff")
	}
	if _, ok := m.takeAbandonedCartBefore(t0.Add(time.Hour)); !ok {
		t.Error("takeAbandonedCartBefore withheld a cart that predates the cutoff")
	}

	m = &userMemory{}
	m.rememberTrial("trial-1", t0, 2)
	if _, _, ok := m.takeTrialBefore(t0.Add(-time.Hour)); ok {
		t.Error("takeTrialBefore released a trial that postdates the cutoff")
	}
	if id, planIdx, ok := m.takeTrialBefore(t0.Add(time.Hour)); !ok || id != "trial-1" || planIdx != 2 {
		t.Errorf("takeTrialBefore = %q, %d, %v; want trial-1, 2, true", id, planIdx, ok)
	}
}

// TestUserMemoryOrderCap pins the bounded-memory invariant that keeps the live
// worker's per-user state flat: only the most recent maxRememberedOrders are
// retained, oldest-first.
func TestUserMemoryOrderCap(t *testing.T) {
	m := &userMemory{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range maxRememberedOrders + 2 {
		m.rememberOrder(pastOrder{id: fmt.Sprintf("ord-%d", i), amount: float64(i), t: base.Add(time.Duration(i) * time.Hour)})
	}
	if len(m.orders) != maxRememberedOrders {
		t.Fatalf("orders len = %d, want cap %d", len(m.orders), maxRememberedOrders)
	}
	if m.orders[0].id != "ord-2" { // the two oldest were dropped
		t.Errorf("oldest surviving order = %s, want ord-2", m.orders[0].id)
	}
}

// TestWeightedIndexDegenerate pins the degenerate-weight contract: an all-zero
// or empty weight slice returns index 0 rather than panicking in IntN(0).
func TestWeightedIndexDegenerate(t *testing.T) {
	r := rand.New(topOfRange{})
	for _, weights := range [][]int{{0, 0, 0}, {}} {
		if got := weightedIndex(r, weights); got != 0 {
			t.Errorf("weightedIndex(%v) = %d, want 0", weights, got)
		}
	}
	if got := weightedIndex(r, []int{1, 1, 1, 0}); got != 2 {
		t.Errorf("the biggest draw picks %d of the weights 1, 1, 1 and 0, want 2", got)
	}
}

// TestBotSessionShape pins that crawler sessions stay web-only, carry a low bot
// score, use bot- distinct ids, and never emit commerce events, so bot traffic
// can't pollute revenue/funnel charts.
func TestBotSessionShape(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		sess := crawl(r, newShelf(catalog), testNow)
		if len(sess) == 0 {
			t.Fatal("empty bot session")
		}
		for _, e := range sess {
			a := e.autoProperties
			if a["$platform"] != "web" {
				t.Fatalf("bot event on non-web platform %v", a["$platform"])
			}
			if score, ok := a["$bot_score"].(int); !ok || score < 1 || score > 28 {
				t.Fatalf("bot $bot_score = %v, want 1-28", a["$bot_score"])
			}
			if !strings.HasPrefix(e.distinctID, "bot-") {
				t.Fatalf("bot distinct id = %q, want bot- prefix", e.distinctID)
			}
			switch e.kind {
			case "purchase", "add_to_cart", "checkout_started", "trial_started":
				t.Fatalf("bot emitted commerce event %q", e.kind)
			}
		}
	}
}

// TestToLiveEventsCopiesAllFields pins the boundary from event to LiveEvent:
// every field round-trips, and a field-count check guards against a new event
// field silently going unmapped.
func TestToLiveEventsCopiesAllFields(t *testing.T) {
	e := event{
		eventID:          "evt",
		distinctID:       "did",
		sessionID:        "sid",
		kind:             "purchase",
		occurTime:        time.Unix(1_700_000_000, 0).UTC(),
		autoProperties:   map[string]any{"$k": "v"},
		customProperties: map[string]any{"amount": 1.0},
	}
	got := toLiveEvents([]event{e})
	if len(got) != 1 {
		t.Fatalf("toLiveEvents len = %d, want 1", len(got))
	}
	le := got[0]
	if le.EventID != e.eventID || le.DistinctID != e.distinctID || le.SessionID != e.sessionID ||
		le.Kind != e.kind || !le.OccurTime.Equal(e.occurTime) {
		t.Fatalf("scalar field mismatch: %+v vs %+v", le, e)
	}
	if le.AutoProperties["$k"] != "v" || le.CustomProperties["amount"] != 1.0 {
		t.Fatalf("property maps not copied: %+v", le)
	}
	if ne, nl := reflect.TypeFor[event]().NumField(), reflect.TypeFor[LiveEvent]().NumField(); ne != nl {
		t.Errorf("event has %d fields, LiveEvent has %d; toLiveEvents must map all of them", ne, nl)
	}
}

// TestAutoAnyMapToVariantMap pins how a Go type maps to a ClickHouse Variant
// slot. A mis-slotted type would silently mistype a ClickHouse column on every
// demo event.
func TestAutoAnyMapToVariantMap(t *testing.T) {
	ctx := context.Background()
	out := autoAnyMapToVariantMap(ctx, "proj", map[string]any{
		"i":    7,           // int to Int64
		"i64":  int64(9),    // int64 to Int64
		"b":    true,        // bool to Bool
		"f":    3.14,        // float to Float64
		"plan": "pro",       // custom string to String
		"junk": []int{1, 2}, // unhandled to String
	})
	want := map[string]struct {
		chType string
		value  any
	}{
		"i":    {"Int64", int64(7)},
		"i64":  {"Int64", int64(9)},
		"b":    {"Bool", true},
		"f":    {"Float64", 3.14},
		"plan": {"String", "pro"},
		"junk": {"String", "[1 2]"},
	}
	for k, w := range want {
		v, ok := out[k]
		if !ok {
			t.Errorf("key %q missing from variant map", k)
			continue
		}
		if v.Type() != w.chType || v.Any() != w.value {
			t.Errorf("key %q = %s(%v), want %s(%v)", k, v.Type(), v.Any(), w.chType, w.value)
		}
	}
	// Empty/nil input yields a nil map so the column is omitted on the wire.
	if got := autoAnyMapToVariantMap(ctx, "proj", nil); got != nil {
		t.Errorf("autoAnyMapToVariantMap(nil) = %v, want nil", got)
	}
	if got := autoAnyMapToVariantMap(ctx, "proj", map[string]any{}); got != nil {
		t.Errorf("autoAnyMapToVariantMap(empty) = %v, want nil", got)
	}

	// Non-finite floats stay in the Float64 slot (ClickHouse Float64 carries
	// nan/inf natively). This is a deliberate behavior change from the old proto
	// path, which coerced them to String. A silent column-type flip here would
	// mistype the property on every affected event.
	for _, nf := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		got := autoAnyMapToVariantMap(ctx, "proj", map[string]any{"nf": nf})
		if v, ok := got["nf"]; !ok || v.Type() != "Float64" {
			t.Errorf("non-finite %v slotted as %q, want Float64", nf, got["nf"].Type())
		}
	}
}

// TestPageViewInjectedOnWebNavigation pins the storefront page_view emission: a
// web step that lands on a new page gets a page_view injected immediately before
// it carrying the same url (so page_view stays the dominant kind), while a step
// that doesn't move the page (scroll) gets none. In browse, product_list_viewed
// always navigates to a collection page and scroll always follows it without
// moving, so both are deterministic regardless of which products are sampled.
func TestPageViewInjectedOnWebNavigation(t *testing.T) {
	sess := played(t, &deviceProfiles[0], &link{}, journeyByName(webJourneys, "browse")) // desktop web

	// product_list_viewed always changes the page, so it is preceded by an
	// injected page_view sharing its url (the explicit home page_view sits on
	// "/", so a matching-url predecessor is necessarily the injected one).
	j := indexOfKind(sess, "product_list_viewed")
	if j < 1 || sess[j-1].kind != "page_view" {
		t.Fatalf("product_list_viewed (at %d) not preceded by a page_view: %v", j, kindsOf(sess))
	}
	if sess[j-1].autoProperties["$url"] != sess[j].autoProperties["$url"] {
		t.Errorf("injected page_view url %v != following event url %v",
			sess[j-1].autoProperties["$url"], sess[j].autoProperties["$url"])
	}
	// scroll doesn't move the page (it follows product_list_viewed directly), so
	// no page_view is injected for it.
	k := indexOfKind(sess, "scroll")
	if k < 1 || sess[k-1].kind == "page_view" {
		t.Errorf("scroll (at %d) was preceded by a page_view; scroll must not inject one: %v", k, kindsOf(sess))
	}
}

// played is what somebody does on one visit to the script's shop. from is what brings them to the website, or nil in the app.
func played(t *testing.T, device *deviceProfile, from *link, j journeyDef) []event {
	t.Helper()
	w := testWorld(t, testScript(1))
	return w.session(&visit{day: dayOf(w.script.Start), at: w.script.Start, device: device, from: from, steps: j.steps}, &userMemory{})
}

func indexOfKind(sess []event, kind string) int {
	for i, e := range sess {
		if e.kind == kind {
			return i
		}
	}
	return -1
}

func kindsOf(sess []event) []string {
	out := make([]string, len(sess))
	for i, e := range sess {
		out[i] = e.kind
	}
	return out
}

// TestPageViewNotInjectedOnApp pins that the page_view injection is web-only:
// an app session never gets synthetic page_view events.
func TestPageViewNotInjectedOnApp(t *testing.T) {
	sess := played(t, &deviceProfiles[len(deviceProfiles)-1], nil, journeyByName(appJourneys, "app-browse")) // android app
	for _, e := range sess {
		if e.kind == "page_view" {
			t.Fatalf("app session emitted a page_view (web-only injection leaked)")
		}
	}
}
