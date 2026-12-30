package seed

import (
	"math/rand/v2"
	"strings"
	"testing"
)

var pageTypes = map[string]bool{
	"Home": true, "Collections": true, "Product": true, "Search": true, "Cart": true,
	"Checkout": true, "Confirmation": true, "Guide": true, "Club": true, "Account": true,
}

func TestWebEventsCarryPageType(t *testing.T) {
	landings, viewed, webSessions := map[string]int{}, map[string]bool{}, map[string]bool{}
	for _, e := range shopEvents(t).Events {
		if e.AutoProperties["$platform"] != "web" {
			continue
		}
		pt, _ := e.CustomProperties["page_type"].(string)
		if !pageTypes[pt] {
			t.Fatalf("web %s event has page_type %q", e.Kind, pt)
		}
		if e.Kind == "page_view" {
			viewed[pt] = true
		}
		if strings.HasPrefix(e.DistinctID, "user-") && !webSessions[e.SessionID] {
			webSessions[e.SessionID] = true
			landings[pt]++
		}
	}
	for pt := range pageTypes {
		if !viewed[pt] {
			t.Errorf("no page_view has page_type %s", pt)
		}
	}
	for _, pt := range []string{"Product", "Collections", "Guide", "Search"} {
		if landings[pt]*100 < len(webSessions)*3 {
			t.Errorf("%d of %d web sessions land on %s, want at least 3%%: %v", landings[pt], len(webSessions), pt, landings)
		}
	}
}

// The web SDK sends where a clicked link goes, and nothing for any other click.
func TestClickedLinksCarryHref(t *testing.T) {
	pages := map[string]bool{"/checkout": true}
	for _, p := range webPages {
		pages[p[0]] = true
	}
	for _, c := range categories {
		pages["/collections/"+c] = true
	}
	for _, a := range helpArticles {
		pages["/help/"+a.id] = true
	}

	links := 0
	st := &sessionState{r: rand.New(rand.NewPCG(1, 2))}
	for range 1000 {
		props := st.apply(step{kind: "click"})
		href, ok := props["href"].(string)
		if ok != (props["tag"] == "A") {
			t.Fatalf("click on %v has href %q", props["tag"], href)
		}
		if !ok {
			continue
		}
		links++
		if path, found := strings.CutPrefix(href, storeURL); !found || !pages[path] {
			t.Fatalf("clicked link goes to %q, no page of the store", href)
		}
	}
	if links == 0 {
		t.Error("no click landed on a link")
	}
}

// The web SDK sends what a clicked link or button is called, and nothing for
// a click elsewhere.
func TestClickedControlsCarryLabel(t *testing.T) {
	labeled := map[any]int{}
	st := &sessionState{r: rand.New(rand.NewPCG(1, 2))}
	for range 1000 {
		props := st.apply(step{kind: "click"})
		label, ok := props["label"]
		if !ok {
			if (props["tag"] == "A" || props["tag"] == "BUTTON") && props["text"] != "" {
				t.Fatalf("click on %v %q has no label", props["tag"], props["text"])
			}
			continue
		}
		if props["tag"] != "A" && props["tag"] != "BUTTON" || label == "" || label != props["text"] {
			t.Fatalf("click on %v %q has label %q", props["tag"], props["text"], label)
		}
		labeled[props["tag"]]++
	}
	if labeled["A"] == 0 || labeled["BUTTON"] == 0 {
		t.Errorf("labeled clicks by tag: %v, want both A and BUTTON", labeled)
	}
}

func TestPurchaseCarriesBoardProperties(t *testing.T) {
	methods := map[string]map[string]bool{
		"web":     {"card": true, "paypal": true, "apple_pay": true, "google_pay": true},
		"ios":     {"apple_pay": true, "card": true, "paypal": true},
		"android": {"google_pay": true, "card": true, "paypal": true},
	}
	checked := map[string]int{}
	for _, e := range shopEvents(t).Events {
		if e.Kind != "purchase" {
			continue
		}
		c, platform := e.CustomProperties, e.AutoProperties["$platform"].(string)
		checked[platform]++
		if name, _ := c["productName"].(string); name == "" {
			t.Fatalf("purchase without productName: %v", c)
		}
		if m, _ := c["paymentMethod"].(string); !methods[platform][m] {
			t.Fatalf("%s purchase has paymentMethod %q", platform, m)
		}
		if platform == "web" && c["page_type"] != "Confirmation" {
			t.Fatalf("web purchase on page_type %v, want Confirmation", c["page_type"])
		}
	}
	for platform := range methods {
		if checked[platform] == 0 {
			t.Errorf("nobody ordered on %s", platform)
		}
	}
}

func TestBotProfilesTagLikeIngest(t *testing.T) {
	want := []string{"Googlebot", "bingbot", "AhrefsBot", "SemrushBot", "asn:16509", "screen:800x600"}
	if len(botProfiles) != len(want) {
		t.Fatalf("%d bot profiles, want %d", len(botProfiles), len(want))
	}
	for i, bp := range botProfiles {
		if reason, _ := botTag(bp); reason != want[i] {
			t.Errorf("bot profile %d (%q) tags as %q, want %q", i, bp.browser, reason, want[i])
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		for _, e := range crawl(r, newShelf(catalog), testNow) {
			if e.autoProperties["$bot"] != true {
				t.Fatalf("bot event without $bot: %v", e.autoProperties)
			}
			if r, _ := e.autoProperties["$bot_reason"].(string); r == "" {
				t.Fatalf("bot event without $bot_reason: %v", e.autoProperties)
			}
		}
	}
}

func TestAppAndClubEventProperties(t *testing.T) {
	opens, invoices := 0, 0
	for _, events := range generatedEvents(t) {
		for _, e := range events {
			switch e.kind {
			case "app_open":
				opens++
				if ms, _ := e.customProperties["cold_start_ms"].(int); ms <= 0 {
					t.Fatalf("app_open cold_start_ms = %v", e.customProperties["cold_start_ms"])
				}
			case "invoice_paid":
				invoices++
				if name, _ := e.customProperties["planName"].(string); name == "" {
					t.Fatalf("invoice_paid without planName: %v", e.customProperties)
				}
			}
		}
	}
	if opens == 0 || invoices == 0 {
		t.Fatalf("generated %d app opens and %d invoices; want both", opens, invoices)
	}
}

func TestScrollDepthFollowsPageType(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	avg := func(path string) float64 {
		var sum int
		for range 4000 {
			sum += scrollDepth(r, "web", path)
		}
		return float64(sum) / 4000
	}
	if guide, cart := avg("/help/harness-sizing"), avg("/cart"); guide < cart+30 {
		t.Errorf("guides average %.0f%% scrolled, carts %.0f%%; want guides well ahead", guide, cart)
	}
}
