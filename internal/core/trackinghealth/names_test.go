package trackinghealth

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const nonstandardNames = healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_NONSTANDARD_NAMES

// Two of pug's own names with the same letters would each be a misspelling of the
// other.
func TestOwnNamesDifferInTheirLetters(t *testing.T) {
	events := map[string]string{}
	for kind, md := range wellKnown {
		if other, found := events[letters(kind)]; found {
			t.Errorf("events %s and %s have the same letters", kind, other)
		}
		events[letters(kind)] = kind
		properties := map[string]string{}
		for i := range md.Fields().Len() {
			f := md.Fields().Get(i)
			sent, proto := f.JSONName(), string(f.Name())
			if other, found := properties[letters(sent)]; found {
				t.Errorf("%s: properties %s and %s have the same letters", kind, sent, other)
			}
			properties[letters(sent)] = sent
			if letters(sent) != letters(proto) {
				t.Errorf("%s: %s and its proto name %s have different letters", kind, sent, proto)
			}
		}
	}
}

func TestOtherNames(t *testing.T) {
	spellings, listed := map[string]string{}, map[string]string{}
	for kind := range wellKnown {
		spellings[letters(kind)] = kind
	}
	for own, names := range otherNames {
		if _, found := wellKnown[own]; !found {
			t.Errorf("pug has no event %s", own)
		}
		for _, name := range names {
			if kind, found := spellings[letters(name)]; found {
				t.Errorf("%s, listed for %s, is a spelling of pug's own %s", name, own, kind)
			}
			if other, found := listed[letters(name)]; found {
				t.Errorf("%s is listed for both %s and %s", name, other, own)
			}
			listed[letters(name)] = own
		}
	}
}

func TestOwnName(t *testing.T) {
	for kind, want := range map[string]string{
		"pageview":        "page_view",
		"PageView":        "page_view",
		"page-view":       "page_view",
		"__PAGE.VIEW__":   "page_view",
		"sign_up":         "signup",
		"Purchase":        "purchase",
		"begin_checkout":  "checkout_started",
		"order_completed": "purchase",
		"order.completed": "purchase",
		"orderCompleted":  "purchase",
		"mcp_tool_call":   "mcp_tool_called",
		"mcp_tools_list":  "mcp_tools_listed",
		// Pug's own.
		"page_view": "",
		"signup":    "",
		"purchase":  "",
		// A site's own Click is another event than the one pug-web sends.
		"click":       "",
		"Click":       "",
		"RageClick":   "",
		"dead.click":  "",
		"Scroll":      "",
		"formStart":   "",
		"Form-Submit": "",
		// Nobody's guess: a typing error, a plural, or a name that can mean more.
		"page_veiw":        "",
		"page_views":       "",
		"add_payment_info": "",
		"view_item":        "",
		"tour_booked":      "",
		"":                 "",
	} {
		if got := ownName(kind); got != want {
			t.Errorf("ownName(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestOwnProperty(t *testing.T) {
	for _, tc := range []struct{ kind, property, want string }{
		{"add_to_cart", "productId", "productId"},
		{"add_to_cart", "product_id", "productId"},
		{"add_to_cart", "ProductID", "productId"},
		{"add_to_cart", "product-id", "productId"},
		{"add_to_cart", "Product Id", "productId"},
		{"add_to_cart", "product", ""},
		{"add_to_cart", "colour", ""},
		{"add_to_cart", "pr\u043eductId", ""}, // with a Cyrillic o
		{"add_to_cart", "", ""},
		{"page_view", "ProductID", ""},
		{"tour_booked", "ProductID", ""},
	} {
		var got string
		if f := ownProperty(tc.kind, tc.property); f != nil {
			got = f.JSONName()
		}
		if got != tc.want {
			t.Errorf("ownProperty(%s, %q) = %q, want %q", tc.kind, tc.property, got, tc.want)
		}
	}
}

// listedName and listedProperty are one row of a check's answer.
type (
	listedName struct {
		Kind, Own                   string
		Events, Visitors, OwnEvents int64
		Duplicate                   bool
		Last                        time.Time
	}
	listedProperty struct {
		Kind, Property, Own string
		Last                time.Time
	}
)

// namesIn returns the rows c lists.
func namesIn(c *healthv1.TrackingCheck) (names []listedName, properties []listedProperty) {
	for _, e := range c.GetNonstandardNames().GetEvents() {
		names = append(names, listedName{
			e.GetEventKind(), e.GetWellKnownEventKind(), e.GetEventCount(), e.GetVisitorCount(), e.GetWellKnownEventCount(),
			e.GetDuplicate(), e.GetLastEventTime().AsTime(),
		})
	}
	for _, p := range c.GetNonstandardNames().GetProperties() {
		properties = append(properties, listedProperty{
			p.GetEventKind(), p.GetName(), p.GetWellKnownName(), p.GetLastEventTime().AsTime(),
		})
	}
	return names, properties
}

func TestNonstandardNamesCheck(t *testing.T) {
	last := on(10, 12)
	pageview := func(ownEvents, twins int64) otherName {
		return otherName{kind: "pageview", visitors: 40, last: last, events: 100, ownEvents: ownEvents, twins: twins}
	}
	listed := func(ownEvents int64, duplicate bool) []listedName {
		return []listedName{{"pageview", "page_view", 100, 40, ownEvents, duplicate, last}}
	}
	productID := func(property string) []otherSpelling {
		return []otherSpelling{{kind: "add_to_cart", property: property, last: last}}
	}
	for _, tc := range []struct {
		name       string
		names      []otherName
		spellings  []otherSpelling
		want       healthv1.TrackingCheckState
		listed     []listedName
		properties []listedProperty
	}{
		{name: "nothing", want: ok},
		{name: "pug's name never came", names: []otherName{pageview(0, 0)}, want: info, listed: listed(0, false)},
		{name: "9 in 10 have a twin", names: []otherName{pageview(500, 90)}, want: info, listed: listed(500, true)},
		{name: "fewer have one", names: []otherName{pageview(500, 89)}, want: info, listed: listed(500, false)},
		{
			name: "a property", want: info,
			spellings: productID("product-id"), properties: []listedProperty{{"add_to_cart", "product-id", "productId", last}},
		},
		{
			name: "a very long property", want: info, spellings: productID("product" + strings.Repeat("_", 200) + "id"),
			properties: []listedProperty{{"add_to_cart", "product" + strings.Repeat("_", 121), "productId", last}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := nonstandardNamesCheck(tc.names, tc.spellings)
			names, properties := namesIn(c)
			if c.GetState() != tc.want || !slices.Equal(names, tc.listed) || !slices.Equal(properties, tc.properties) {
				t.Errorf("check = %v, want %v, %v, %v", c, tc.want, tc.listed, tc.properties)
			}
			if !c.HasNonstandardNames() || c.HasEventCount() || c.HasOldestEventTime() || c.HasNewestEventTime() {
				t.Errorf("check = %v, want its details, and no count or times of its own", c)
			}
		})
	}
}

// sentOnce is one event of kind that visitor sent at at.
func sentOnce(kind, visitor string, at time.Time) testutil.Event {
	return testutil.Event{Kind: kind, DistinctID: visitor, OccurTime: at}
}

func TestNonstandardNamesFindsEvents(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	ago := func(days int) time.Time { return now.Add(-time.Hour - time.Duration(days)*day24) }
	bot, other := sentOnce("Sign-Up", "crawler", ago(1)), sentOnce("pageview", "u5", ago(1))
	bot.Auto = map[string]string{"$bot": "true"}
	other.ProjectID = "p_other"
	f.insert(
		// Both names, by the same visitors.
		sentOnce("page_view", "u1", ago(1)), sentOnce("pageview", "u1", ago(1)),
		sentOnce("page_view", "u2", ago(2)), sentOnce("pageview", "u2", ago(2)),
		sentOnce("page_view", "u3", ago(2)), sentOnce("pageview", "u3", ago(2)),
		sentOnce("page_view", "u4", ago(2)),
		// A browser's and a server's, for two visitor ids.
		sentOnce("purchase", "u1", ago(3)), sentOnce("order_completed", "customer-1", ago(3)),
		sentOnce("order_completed", "customer-2", ago(4)),
		// Never under pug's name, and once before the window.
		sentOnce("begin_checkout", "u1", ago(31)), sentOnce("begin_checkout", "u1", ago(29)), sentOnce("begin_checkout", "u1", ago(28)),
		// Replaced, since pug's name came 2 days later, and not yet, a minute sooner.
		sentOnce("Logout", "u1", ago(10)), sentOnce("signout", "u2", ago(8)),
		sentOnce("Share", "u1", ago(7)), sentOnce("share", "u2", ago(5).Add(-time.Minute)),
		// Followed by another wrong name alone.
		sentOnce("refund", "u1", ago(12)), sentOnce("orderRefunded", "u1", ago(6)),
		// Not in the window, or not yet.
		sentOnce("login", "u1", ago(31)), sentOnce("Search", "u1", now.Add(day24)), sentOnce("pageview", "u1", now.Add(day24)),
		// The site's own, and one that pug-web sends.
		sentOnce("tour_booked", "u1", ago(1)), sentOnce("Click", "u1", ago(1)), sentOnce("click", "u1", ago(1)),
		bot, other,
	)
	c := f.check(Project{}, now, nonstandardNames)
	want := []listedName{
		{"pageview", "page_view", 3, 3, 4, true, ago(1)},
		{"order_completed", "purchase", 2, 2, 1, false, ago(3)},
		{"Share", "share", 1, 1, 1, false, ago(7)},
		{"begin_checkout", "checkout_started", 2, 1, 0, false, ago(28)},
		{"orderRefunded", "order_refunded", 1, 1, 0, false, ago(6)},
		{"refund", "order_refunded", 1, 1, 0, false, ago(12)},
	}
	names, properties := namesIn(c)
	if diff := cmp.Diff(want, names); c.GetState() != info || diff != "" || properties != nil {
		t.Errorf("state = %v, properties = %v, events (-want +got):\n%s", c.GetState(), properties, diff)
	}
}

// A twin comes from the same visitor on the same day, and is the twin of one
// event alone.
func TestNonstandardNamesFindsTwins(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	twins := func(n int) []testutil.Event {
		var out []testutil.Event
		for i := range n {
			visitor, at := fmt.Sprintf("u%d", i), now.Add(-time.Duration(i)*day24)
			out = append(out, sentOnce("pageview", visitor, at.Add(-2*time.Hour)), sentOnce("page_view", visitor, at.Add(-time.Hour)))
		}
		return out
	}
	alone := sentOnce("pageview", "late", on(29, 12))
	for i, tc := range []struct {
		name string
		sent []testutil.Event
		want bool
	}{
		{"9 of 10 have one", append(twins(9), alone), true},
		{"8 of 9 have one", append(twins(8), alone), false},
		{"another visitor's", append(twins(8), alone, sentOnce("page_view", "early", on(29, 12))), false},
		{"another day's", append(twins(8), alone, sentOnce("page_view", "late", on(28, 12))), false},
		{"one for two", append(twins(7), alone, alone, sentOnce("page_view", "late", on(29, 11))), false},
		{"two for two", append(twins(7), alone, alone, sentOnce("page_view", "late", on(29, 11)), sentOnce("page_view", "late", on(29, 13))), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("p_%d", i)
			for i := range tc.sent {
				tc.sent[i].ProjectID = project
			}
			f.insert(tc.sent...)
			names, _ := namesIn(f.check(Project{ID: project}, now, nonstandardNames))
			if len(names) != 1 || names[0].Duplicate != tc.want {
				t.Errorf("events = %v, want one, a duplicate: %t", names, tc.want)
			}
		})
	}
}

func TestNonstandardNamesFindsProperties(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	ago := func(days int) time.Time { return now.Add(-time.Hour - time.Duration(days)*day24) }
	with := func(kind string, at time.Time, properties ...string) testutil.Event {
		e := testutil.Event{Kind: kind, OccurTime: at, Custom: map[string]string{}}
		for _, p := range properties {
			e.Custom[p] = "1"
		}
		return e
	}
	other := with("add_to_cart", ago(1), "Sku")
	other.ProjectID = "p_other"
	f.insert(
		with("add_to_cart", ago(3), "productId", "product_id", "colour"),
		with("add_to_cart", ago(2), "ProductID"), with("add_to_cart", ago(1), "ProductID"),
		// Replaced, by either right spelling.
		with("add_to_cart", ago(10), "Quantity", "cart-id", "product-name"),
		with("add_to_cart", ago(8), "quantity", "cartId", "product_name"), with("add_to_cart", ago(20), "cart_id", "productName"),
		// Not yet, a minute sooner.
		with("signup", ago(7), "Method"), with("signup", ago(5).Add(-time.Minute), "method"),
		// Not by another wrong spelling, another property or another event's.
		with("purchase", ago(12), "Payment-Method"), with("purchase", ago(4), "payment method"),
		with("purchase", ago(1), "amount"), with("purchase", ago(20), "Quantity"),
		// The last time counts, though the names are kept by month.
		with("purchase", on(0, 13), "Quantity"),
		// Not in the window, or not yet.
		with("add_to_cart", ago(31), "Brand"), with("add_to_cart", now.Add(3*day24), "Category"),
		// By a clock that runs ahead, but in the month's days.
		with("purchase", now.Add(day24), "Currency"),
		with("add_to_cart", ago(1), "SKU"), with("add_to_cart", now.Add(day24+10*time.Hour), "sku"),
		// The site's own event, another event's property, and another project's.
		with("tour_booked", ago(1), "ProductID"), with("signup", ago(1), "ProductID"), other,
	)
	c := f.check(Project{}, now, nonstandardNames)
	want := []listedProperty{
		{"purchase", "Currency", "currency", now},
		{"add_to_cart", "ProductID", "productId", ago(1)},
		{"add_to_cart", "SKU", "sku", ago(1)},
		{"purchase", "payment method", "paymentMethod", ago(4)},
		{"signup", "Method", "method", ago(7)},
		{"purchase", "Payment-Method", "paymentMethod", ago(12)},
		{"purchase", "Quantity", "quantity", ago(20)},
	}
	names, properties := namesIn(c)
	if diff := cmp.Diff(want, properties); c.GetState() != info || diff != "" || names != nil {
		t.Errorf("state = %v, events = %v, properties (-want +got):\n%s", c.GetState(), names, diff)
	}
}

// Of the events the check lists those that the most visitors sent, and of the properties
// the latest, however many events either came on.
func TestNonstandardNamesListsTwentyOfEach(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	var events []testutil.Event
	var wantNames []listedName
	var wantProperties []listedProperty
	for i := range 2 * maxNames {
		// The first name, with one dash, had the most visitors, and the first property came last.
		dashes, visitors := strings.Repeat("-", i+1), int64(2*maxNames-i)
		name, property, sentAt := "page"+dashes+"view", "product"+dashes+"id", now.Add(-time.Duration(i+1)*time.Hour)
		for v := range visitors {
			events = append(events, sentOnce(name, fmt.Sprintf("u%d", v), now.Add(-time.Hour)))
		}
		cart := sentOnce("add_to_cart", "u1", sentAt)
		cart.Custom = map[string]string{property: "1"}
		events = append(events, cart)
		if i < maxNames {
			wantNames = append(wantNames, listedName{name, "page_view", visitors, visitors, 0, false, now.Add(-time.Hour)})
			wantProperties = append(wantProperties, listedProperty{"add_to_cart", property, "productId", sentAt})
			continue
		}
		for range 60 {
			events = append(events, sentOnce(name, "u0", now.Add(-time.Hour)), cart)
		}
	}
	f.insert(events...)
	names, properties := namesIn(f.check(Project{}, now, nonstandardNames))
	if diff := cmp.Diff(wantNames, names); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantProperties, properties); diff != "" {
		t.Errorf("properties (-want +got):\n%s", diff)
	}
}

// Names that pug's own replaced, or that only a crawler, another project or another month
// sent, don't take the place of what the check lists, and neither do another event's
// properties.
func TestNonstandardNamesLimitsOnlyWhatItLists(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	sentAt, before := now.Add(-time.Hour), now.Add(-3*day24)
	var events []testutil.Event
	for i := range 2 * maxNames {
		dashes := strings.Repeat("-", i+1)
		for _, visitor := range []string{"u2", "u3"} {
			bot := sentOnce("page"+dashes+"view", visitor, sentAt)
			other, early, late := bot, bot, bot
			bot.Auto = map[string]string{"$bot": "true"}
			other.ProjectID = "p_other"
			early.OccurTime = now.Add(-window - time.Hour)
			late.OccurTime = now.Add(time.Hour)
			events = append(events, bot, other, early, late, sentOnce("sign"+dashes+"up", visitor, before))
		}
	}
	// spelled is an event of kind with a property of the two words, in 2048 spellings.
	spelled := func(kind string, at time.Time, first, second string) testutil.Event {
		e := sentOnce(kind, "u1", at)
		e.Custom = map[string]string{}
		for i := range 1 << 11 {
			e.Custom[first+strings.NewReplacer("0", "-", "1", "_").Replace(fmt.Sprintf("%011b", i))+second] = "1"
		}
		return e
	}
	// A sign-up has no product, whatever way it's spelled.
	signup, renamed := spelled("signup", sentAt, "product", "id"), spelled("add_to_cart", before, "cart", "id")
	cart := sentOnce("add_to_cart", "u1", sentAt)
	cart.Custom = map[string]string{"cartId": "1"}
	oldest := sentOnce("add_to_cart", "u1", before.Add(-time.Hour))
	oldest.Custom = map[string]string{"ProductID": "1"}
	f.insert(append(events, signup, signup, renamed, renamed, cart, oldest, sentOnce("PageView", "u1", sentAt))...)
	names, properties := namesIn(f.check(Project{}, now, nonstandardNames))
	if diff := cmp.Diff([]listedName{{"PageView", "page_view", 1, 1, 0, false, sentAt}}, names); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]listedProperty{{"add_to_cart", "ProductID", "productId", before.Add(-time.Hour)}}, properties); diff != "" {
		t.Errorf("properties (-want +got):\n%s", diff)
	}
}

// Go and ClickHouse must agree on a name's letters, or one would be read and then
// not known.
func TestLettersOf(t *testing.T) {
	f := setup(t)
	for _, name := range append(slices.Collect(maps.Keys(ownNames)), "Page_View", "order.completed", "Product - Id", "__a..b  c--") {
		var got string
		if err := f.ch.Conn.QueryRow(t.Context(), "SELECT "+lettersOf("?"), name).Scan(&got); err != nil {
			t.Fatalf("read the letters of %q: %v", name, err)
		}
		if want := letters(name); got != want {
			t.Errorf("ClickHouse reads %q as %q, want %q", name, got, want)
		}
	}
}
