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
	almost, replacedAt := last.Add(2*day24-time.Minute), last.Add(2*day24)
	pageview := func(ownEvents, twins int64, ownLast time.Time) otherName {
		return otherName{kind: "pageview", events: 100, visitors: 40, ownEvents: ownEvents, twins: twins, last: last, ownLast: ownLast}
	}
	listed := func(ownEvents int64, duplicate bool) []listedName {
		return []listedName{{"pageview", "page_view", 100, 40, ownEvents, duplicate, last}}
	}
	productID := func(property string, ownLast time.Time) otherSpelling {
		return otherSpelling{kind: "add_to_cart", property: property, own: "productId", last: last, ownLast: ownLast}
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
		{name: "pug's name never came", names: []otherName{pageview(0, 0, time.Time{})}, want: info, listed: listed(0, false)},
		{name: "9 in 10 have a twin", names: []otherName{pageview(500, 90, last)}, want: info, listed: listed(500, true)},
		{name: "fewer have one", names: []otherName{pageview(500, 89, last)}, want: info, listed: listed(500, false)},
		{name: "pug's name came until almost 2 days later", names: []otherName{pageview(500, 0, almost)}, want: info, listed: listed(500, false)},
		{name: "pug's name came until 2 days later", names: []otherName{pageview(500, 0, replacedAt)}, want: ok},
		{
			name: "a property, and one that was replaced", want: info,
			spellings:  []otherSpelling{productID("ProductID", replacedAt), productID("product-id", almost), productID("Product Id", time.Time{})},
			properties: []listedProperty{{"add_to_cart", "product-id", "productId", last}, {"add_to_cart", "Product Id", "productId", last}},
		},
		{
			name: "a very long property", want: info,
			spellings:  []otherSpelling{productID("product"+strings.Repeat("_", 200)+"id", time.Time{})},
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
		// Replaced.
		sentOnce("Logout", "u1", ago(10)), sentOnce("signout", "u2", ago(8)),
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
		{"begin_checkout", "checkout_started", 2, 1, 0, false, ago(28)},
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
		// Not in the window, or not yet.
		with("add_to_cart", ago(31), "Brand"), with("add_to_cart", now.Add(3*day24), "Category"),
		// By a clock that runs ahead, but in the month's days.
		with("purchase", now.Add(day24), "Currency"),
		// The site's own event, another event's property, and another project's.
		with("tour_booked", ago(1), "ProductID"), with("signup", ago(1), "ProductID"), other,
	)
	c := f.check(Project{}, now, nonstandardNames)
	want := []listedProperty{
		{"add_to_cart", "ProductID", "productId", ago(1)},
		{"purchase", "Currency", "currency", now},
	}
	names, properties := namesIn(c)
	if diff := cmp.Diff(want, properties); c.GetState() != info || diff != "" || names != nil {
		t.Errorf("state = %v, events = %v, properties (-want +got):\n%s", c.GetState(), names, diff)
	}
}

func TestNonstandardNamesListsTheMostSent(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	events := []testutil.Event{sentOnce("signup", "u1", now.Add(-time.Hour))}
	var wantNames []listedName
	var wantProperties []listedProperty
	for i := range 45 {
		// 45 visitors sent the first, with one dash, and one the last, with 45.
		dashes, sentAt := strings.Repeat("-", i+1), now.Add(-time.Hour)
		name, property := "page"+dashes+"view", "product"+dashes+"id"
		for v := range int64(45 - i) {
			e := sentOnce(name, fmt.Sprintf("u%d", v), sentAt)
			events = append(events, e)
			e.Kind, e.Custom = "add_to_cart", map[string]string{property: "1"}
			events = append(events, e)
		}
		if i < 20 {
			wantNames = append(wantNames, listedName{Kind: name, Own: "page_view", Events: int64(45 - i), Visitors: int64(45 - i), Last: sentAt})
			wantProperties = append(wantProperties, listedProperty{"add_to_cart", property, "productId", sentAt})
		} else {
			// One visitor sent the others more often than all of them sent any of those.
			for range 60 {
				events = append(events, sentOnce(name, "u0", sentAt))
			}
		}
		if i < 10 {
			// More people sent these, but pug's own name replaced them.
			for v := range 50 {
				events = append(events, sentOnce("sign"+dashes+"up", fmt.Sprintf("u%d", v), now.Add(-3*day24)))
			}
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

// Neither the names that only a crawler, another project or another month sent, nor
// another event's properties, take the place of what the check lists.
func TestNonstandardNamesLimitsOnlyWhatItLists(t *testing.T) {
	f := setup(t)
	now := on(30, 12)
	sentAt := now.Add(-time.Hour)
	var events []testutil.Event
	for i := range 2 * maxNames {
		for _, visitor := range []string{"u2", "u3"} {
			bot := sentOnce("page"+strings.Repeat("-", i+1)+"view", visitor, sentAt)
			other, early, late := bot, bot, bot
			bot.Auto = map[string]string{"$bot": "true"}
			other.ProjectID = "p_other"
			early.OccurTime = now.Add(-window - time.Hour)
			late.OccurTime = now.Add(time.Hour)
			events = append(events, bot, other, early, late)
		}
	}
	// A sign-up has no product, whatever way it's spelled.
	signup := sentOnce("signup", "u1", sentAt)
	signup.Custom = map[string]string{}
	for i := range 1 << 11 {
		signup.Custom["product"+strings.NewReplacer("0", "-", "1", "_").Replace(fmt.Sprintf("%011b", i))+"id"] = "1"
	}
	cart := sentOnce("add_to_cart", "u1", sentAt)
	cart.Custom = map[string]string{"ProductID": "1"}
	f.insert(append(events, signup, signup, sentOnce("PageView", "u1", sentAt), cart)...)
	names, properties := namesIn(f.check(Project{}, now, nonstandardNames))
	if diff := cmp.Diff([]listedName{{"PageView", "page_view", 1, 1, 0, false, sentAt}}, names); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]listedProperty{{"add_to_cart", "ProductID", "productId", sentAt}}, properties); diff != "" {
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
