package seed

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Session construction
// ---------------------------------------------------------------------------

type cartLine struct {
	p   product
	qty int
}

// sessionState carries cart/product/checkout context across a session's
// steps so funnel events reference consistent ids and amounts.
type sessionState struct {
	user  *userProfile
	prof  deviceProfile
	start time.Time
	mem   *userMemory // cross-session memory; may be nil (bots, tests)

	r          *rand.Rand // what the session's details are drawn from
	shop       *shelf
	appVersion string // the one app_install tells
	slowStart  bool   // the app was updated a short while ago
	thrifty    bool   // buys two at most of anything over $30, so that no single order makes a day

	page      string
	pageTitle string

	product    *product
	cart       []cartLine
	cartID     string
	checkoutID string
	discount   float64
	query      string
	planIdx    int  // 0 = unset; clubPlans index+1 so a billing funnel stays on one plan
	purchased  bool // whether this session completed a purchase
}

// buildSession builds one session; aiShare is the chance an organic web session
// arrives from an AI product.
func buildSession(u *userProfile, prof deviceProfile, jd journeyDef, sessionStart, end time.Time, mem *userMemory, aiShare float64) []event {
	if len(jd.steps) == 0 {
		return nil
	}

	r := newSource()
	st := &sessionState{
		user: u, prof: prof, start: sessionStart, mem: mem, r: r, shop: catalogShelf,
		appVersion: latestAppVersionAt(sessionStart), slowStart: recentAppRelease(sessionStart),
	}
	props := buildSessionProps(r, u, prof, sessionStart, aiShare, jd.referrer)
	steps := jd.steps
	if prof.platform == "web" && steps[0] == (step{"page_view", "home"}) {
		medium, _ := props["$utmMedium"].(string)
		referrer, _ := props["$referrerCandidate"].(string)
		steps = append([]step{landingStep(r, medium, referrer)}, steps[1:]...)
	}
	sess := stamped(st.play(steps, props), end)

	// Record that the user has signed up so journeyFor won't force the signup
	// journey again. Keyed on the journey name (set even if the session was
	// truncated mid-build) so the cap holds regardless of step count.
	if mem != nil && (jd.name == webSignupJourney.name || jd.name == appInstallJourney.name) {
		mem.signedUp = true
	}
	return sess
}

// stamped gives a session's events random ids, and moves those after end to end.
func stamped(sess []event, end time.Time) []event {
	sessionID := uuid.New().String()
	for i := range sess {
		e := &sess[i]
		e.eventID, e.sessionID, e.occurTime = uuid.New().String(), sessionID, clampOccurTime(e.occurTime, end)
	}
	return sess
}

// play goes through steps from the session's start on, and returns its events
// without ids. props go on each of them, with the live web page added. Every
// event keeps the landing referrer, which props have as $referrerCandidate, as
// a single-page store's document.referrer does, so $channel holds for the
// whole session.
func (st *sessionState) play(steps []step, props map[string]any) []event {
	st.page, st.pageTitle = webPages["home"][0], webPages["home"][1]
	occur := st.start
	sess := make([]event, 0, len(steps)+2)
	emit := func(kind string, customProps map[string]any) {
		autoProps := copyProps(props)
		if st.prof.platform == "web" {
			autoProps["$url"] = storeURL + st.page
			autoProps["$pageTitle"] = st.pageTitle
			if r, ok := autoProps["$referrerCandidate"]; ok && r != "" {
				autoProps["$referrer"] = r
			}
			customProps["page_type"] = pageType(st.page)
		}
		delete(autoProps, "$referrerCandidate")
		applyAttribution(autoProps)

		sess = append(sess, event{
			distinctID:       st.user.id,
			kind:             kind,
			occurTime:        occur,
			autoProperties:   autoProps,
			customProperties: customProps,
		})
	}

	for i, stp := range steps {
		if i > 0 {
			occur = occur.Add(time.Duration(8+st.r.Int64N(95)) * time.Second)
		}
		prevPage := st.page
		customProps := st.apply(stp)

		// A real storefront fires a page_view on every page load; the semantic
		// event (product_viewed, cart_viewed and so on) follows on the same
		// page. Emit that page_view for web navigations that landed on a new
		// page so page_view stays the dominant event kind instead of scroll.
		// The explicit {page_view} steps already are page_views, so skip those.
		if st.prof.platform == "web" && stp.kind != "page_view" && st.page != prevPage {
			emit("page_view", map[string]any{})
			occur = occur.Add(time.Duration(1+st.r.Int64N(4)) * time.Second)
		}
		emit(stp.kind, customProps)
	}

	// A cart left un-purchased is remembered so a later session (push
	// recovery or an organic return to the cart) can pick it up.
	if st.mem != nil && len(st.cart) > 0 && !st.purchased {
		st.mem.rememberAbandonedCart(st.cart, st.start)
	}
	return sess
}

// buildSessionProps returns auto-props that stay constant within a session.
func buildSessionProps(r *rand.Rand, u *userProfile, prof deviceProfile, sessionStart time.Time, aiShare float64, referrer string) map[string]any {
	props := deviceProps(r, prof, u.geo.locale)
	if prof.platform != "web" {
		props["$appVersion"] = appVersionAt(r, sessionStart)
	}

	if prof.platform == "web" {
		// ~25% of web sessions arrive via a campaign; promos push that share
		// up and stamp their own campaign name on most campaign traffic.
		promoName, promo := activePromo(sessionStart)
		acquisition := float64(0.25)
		if promo {
			acquisition = promoAcquisitionShare
		}
		if referrer != "" {
			props["$referrerCandidate"] = referrer
		} else if r.Float64() < acquisition {
			utm := utmEntries[r.IntN(len(utmEntries))]
			props["$utmSource"] = utm.source
			props["$utmMedium"] = utm.medium
			if promo && r.Float64() < promoCampaignShare {
				props["$utmCampaign"] = promoName
			} else {
				props["$utmCampaign"] = utmCampaigns[r.IntN(len(utmCampaigns))]
			}
			if utm.term != "" {
				props["$utmTerm"] = utm.term
			}
			if utm.content != "" {
				props["$utmContent"] = utm.content
			}
			props["$referrerCandidate"] = utm.referrer
		} else if r.Float64() < aiShare {
			ref := aiReferrals[weightedIndexR(r, aiReferralWeights)]
			props["$referrerCandidate"] = ref.referrer
			if ref.utmSource != "" {
				props["$utmSource"] = ref.utmSource
			}
		} else {
			props["$referrerCandidate"] = organicReferrers[r.IntN(len(organicReferrers))]
		}
	}

	maps.Copy(props, placeProps(r, u.geo))
	return props
}

func deviceProps(r *rand.Rand, prof deviceProfile, locale string) map[string]any {
	props := map[string]any{
		"$platform":   prof.platform,
		"$os":         prof.os,
		"$locale":     locale,
		"$lib":        sdkLibs[prof.platform],
		"$sdkVersion": sdkVersions[prof.platform],
		"$bot_score":  70 + r.IntN(30), // humans score high
		"$mobile":     prof.mobile,
	}
	if v := prof.osVersions[r.IntN(len(prof.osVersions))]; v != "" {
		props["$osVersion"] = v
	}
	if prof.browser != "" {
		props["$browser"] = prof.browser
		props["$browserVersion"] = prof.browserVersions[r.IntN(len(prof.browserVersions))]
	}
	if prof.device != "" {
		props["$device"] = prof.device
	}
	screen := prof.screens[r.IntN(len(prof.screens))]
	props["$screenWidth"], props["$screenHeight"] = screen[0], screen[1]
	return props
}

func placeProps(r *rand.Rand, geo geoEntry) map[string]any {
	return map[string]any{
		"$continent":  geo.continent,
		"$country":    geo.country,
		"$region":     geo.region,
		"$city":       geo.city,
		"$postalCode": geo.postalCode,
		"$timezone":   geo.timezone,
		// Up to about 2 km either way, so live-map dots scatter around the
		// city instead of stacking on one point.
		"$latitude":  round5(geo.latitude + (r.Float64()-0.5)*0.04),
		"$longitude": round5(geo.longitude + (r.Float64()-0.5)*0.04),
	}
}

var webPages = map[string][2]string{
	"home":   {"/", "Pug & Pals | By dogs, for dogs"},
	"cart":   {"/cart", "Your Cart"},
	"search": {"/search", "Search"},
	"signup": {"/signup", "Create Account"},
	"signin": {"/signin", "Sign In"},
	"orders": {"/account/orders", "Order History"},
	"club":   {"/club", "Pug Club"},
	"help":   {"/help", "Help Center"},
}

var screenClasses = map[string]string{
	"ios":     "ViewController",
	"android": "Activity",
}

// apply executes one journey step: mutates session state (current page,
// cart, checkout ids) and returns the event's custom properties shaped per
// the well-known event catalog.
func (st *sessionState) apply(stp step) map[string]any {
	switch stp.kind {
	case "page_view":
		if p, ok := webPages[stp.arg]; ok {
			st.page, st.pageTitle = p[0], p[1]
		}
		return map[string]any{}

	case "screen_view":
		name := stp.arg
		class := strings.ReplaceAll(name, " ", "") + screenClasses[st.prof.platform]
		return map[string]any{"screenName": name, "screenClass": class}

	case "product_list_viewed":
		cat := categories[st.r.IntN(len(categories))]
		st.page = "/collections/" + cat
		st.pageTitle = strings.ToUpper(cat[:1]) + cat[1:]
		return map[string]any{
			"listId":    "collection-" + cat,
			"listName":  st.pageTitle,
			"category":  cat,
			"itemCount": st.shop.inCategory[cat],
		}

	case "product_viewed":
		p := st.viewProduct(stp.arg)
		return map[string]any{
			"productId": p.id, "productName": p.name, "category": p.category,
			"brand": p.brand, "sku": p.sku, "price": p.price, "currency": "USD",
		}

	case "add_to_cart":
		p := st.currentProduct()
		// Long-tail basket sizes: mostly singles, occasionally a stock-up.
		var qty int
		switch x := st.r.Float32(); {
		case x < 0.70:
			qty = 1
		case x < 0.90:
			qty = 2
		case x < 0.97:
			qty = 3
		default:
			qty = 4 + st.r.IntN(3)
		}
		if st.thrifty && p.price > 30 {
			qty = min(qty, 2)
		}
		st.cart = append(st.cart, cartLine{p: *p, qty: qty})
		return map[string]any{
			"productId": p.id, "price": p.price, "currency": "USD",
			"cartId": st.ensureCartID(), "quantity": qty,
			"category": p.category, "brand": p.brand, "sku": p.sku,
		}

	case "remove_from_cart":
		if len(st.cart) == 0 {
			st.ensureCart()
		}
		line := st.cart[len(st.cart)-1]
		st.cart = st.cart[:len(st.cart)-1]
		return map[string]any{
			"productId": line.p.id, "price": line.p.price, "currency": "USD",
			"cartId": st.ensureCartID(), "quantity": line.qty,
			"category": line.p.category, "brand": line.p.brand, "sku": line.p.sku,
		}

	case "cart_viewed":
		st.ensureCart()
		if p, ok := webPages["cart"]; ok && st.prof.platform == "web" {
			st.page, st.pageTitle = p[0], p[1]
		}
		return map[string]any{
			"cartId": st.ensureCartID(), "itemCount": st.cartCount(),
			"amount": st.cartTotal(), "currency": "USD",
		}

	case "wishlist_added":
		p := st.currentProduct()
		return map[string]any{
			"productId": p.id, "wishlistId": "wl-" + st.user.id,
			"price": p.price, "currency": "USD",
		}

	case "coupon_applied":
		c := coupons[st.r.IntN(len(coupons))]
		st.discount = c.discount
		return map[string]any{
			"couponId": c.id, "couponCode": c.code, "cartId": st.ensureCartID(),
			"discountAmount": c.discount, "currency": "USD",
		}

	case "checkout_started":
		st.ensureCart()
		st.checkoutID = "chk-" + shortID(st.r)
		if st.prof.platform == "web" {
			st.page, st.pageTitle = "/checkout", "Checkout"
		}
		return map[string]any{
			"amount": st.cartTotal(), "currency": "USD",
			"cartId": st.ensureCartID(), "checkoutId": st.checkoutID,
			"itemCount": st.cartCount(),
		}

	case "checkout_step_completed":
		idx := map[string]int{"shipping": 0, "payment": 1, "review": 2}[stp.arg]
		if st.checkoutID == "" {
			st.checkoutID = "chk-" + shortID(st.r)
		}
		return map[string]any{"checkoutId": st.checkoutID, "step": stp.arg, "stepIndex": idx}

	case "purchase":
		st.ensureCart()
		st.purchased = true
		first := st.cart[0].p
		amount := math.Max(round2(st.cartTotal()-st.discount), 0.99)
		orderID := "ord-" + shortID(st.r)
		if st.mem != nil {
			st.mem.rememberOrder(pastOrder{id: orderID, amount: amount, t: st.start})
		}
		if st.prof.platform == "web" {
			st.page, st.pageTitle = "/checkout/confirmation", "Order confirmed"
		}
		membership := "Non-member"
		if st.user.member {
			membership = "Member"
		}
		return map[string]any{
			"productId": first.id, "productName": first.name, "amount": amount, "currency": "USD",
			"orderId": orderID, "quantity": st.cartCount(),
			"category": first.category, "brand": first.brand, "sku": first.sku,
			"paymentMethod": paymentMethod(st.r, st.prof.platform), "membership": membership,
		}

	case "order_refunded":
		reasons := []string{"damaged", "wrong_size", "changed_mind", "late_delivery"}
		// Refund a real past order when the user has one; otherwise fall back
		// to a synthetic order so refund volume survives out-of-order batch
		// generation.
		if st.mem != nil {
			if o, ok := st.mem.takeOrderBefore(st.start); ok {
				return map[string]any{
					"orderId": o.id, "amount": o.amount, "currency": "USD",
					"reason": reasons[st.r.IntN(len(reasons))],
				}
			}
		}
		p := st.shop.pick(st.r)
		return map[string]any{
			"orderId": "ord-" + shortID(st.r), "amount": p.price, "currency": "USD",
			"reason": reasons[st.r.IntN(len(reasons))],
		}

	case "search":
		st.query = searchQueries[st.r.IntN(len(searchQueries))]
		if st.prof.platform == "web" {
			st.page, st.pageTitle = "/search?q="+strings.ReplaceAll(st.query, " ", "+"), "Search"
		}
		return map[string]any{"query": st.query}

	case "search_result_clicked":
		if st.query == "" {
			st.query = searchQueries[st.r.IntN(len(searchQueries))]
		}
		p := st.pickProduct()
		return map[string]any{"query": st.query, "resultId": p.id, "index": st.r.IntN(8)}

	case "recommendation_viewed":
		p := st.shop.pick(st.r)
		return map[string]any{
			"recommendationId": "rec-homepage", "itemId": p.id,
			"source": "homepage", "index": st.r.IntN(6),
		}

	case "recommendation_clicked":
		p := st.pickProduct()
		return map[string]any{
			"recommendationId": "rec-homepage", "itemId": p.id,
			"source": "homepage", "index": st.r.IntN(6),
		}

	case "filter_applied":
		filters := [][2]string{{"size", "S"}, {"size", "L"}, {"flavor", "chicken"}, {"flavor", "salmon"}, {"breed-size", "small-breed"}, {"price", "under-25"}, {"rating", "4-plus"}}
		fl := filters[st.r.IntN(len(filters))]
		return map[string]any{"key": fl[0], "value": fl[1]}

	case "sort_changed":
		dirs := []string{"asc", "desc"}
		return map[string]any{"key": "price", "direction": dirs[st.r.IntN(len(dirs))]}

	case "form_start":
		return map[string]any{"formId": stp.arg + "-form", "formName": stp.arg}

	case "form_submit":
		return map[string]any{"formId": stp.arg + "-form", "formName": stp.arg, "action": "/api/" + stp.arg}

	case "video_started", "video_completed":
		return map[string]any{"videoId": st.videoID()}

	case "video_play", "video_pause":
		return map[string]any{"videoId": st.videoID(), "position": float64(st.r.IntN(90))}

	case "notification_received", "notification_clicked", "notification_dismissed":
		campaign := stp.arg
		if campaign == "" {
			campaign = pushCampaigns[st.r.IntN(len(pushCampaigns))]
		}
		return map[string]any{"campaignId": "camp-" + campaign, "notificationType": "push"}

	case "nps_submitted":
		// Skew toward promoters with a detractor tail.
		scores := []int{10, 10, 10, 10, 9, 9, 9, 9, 8, 8, 6, 4}
		return map[string]any{"score": scores[st.r.IntN(len(scores))]}

	case "feedback_submitted":
		reviews := []string{
			"Five stars. Ate the box too.",
			"The squeaky duck went silent after surgery. 10/10 would operate again.",
			"Ordered one tennis ball. Where are the other 63?",
			"Harness makes me look professional. Squirrels now respect me.",
			"Delivery human was very pettable. Subscribing.",
			"The forbidden sock is everything I dreamed of.",
			"Slow feeder bowl is a scam. I am simply faster now.",
			"Bed claims to be my size. It is. I still sleep on the human's side.",
			"Treats arrived. Memory of treats also arrived. Send more.",
			"GPS tag works great, my human found me at the cat's house in minutes.",
		}
		return map[string]any{
			"feedbackId": "fb-" + shortID(st.r),
			"category":   "product",
			"comment":    reviews[st.r.IntN(len(reviews))],
		}

	case "help_article_viewed":
		a := helpArticles[st.r.IntN(len(helpArticles))]
		for _, h := range helpArticles {
			if h.id == stp.arg {
				a = h
			}
		}
		if st.prof.platform == "web" {
			st.page, st.pageTitle = "/help/"+a.id, a.title
		}
		return map[string]any{"articleId": a.id, "articleTitle": a.title, "category": a.category}

	case "trial_started":
		p := st.plan()
		trialID := "trial-" + shortID(st.r)
		if st.mem != nil {
			st.mem.rememberTrial(trialID, st.start, st.planIdx)
		}
		return map[string]any{"trialId": trialID, "planId": p.id, "planName": p.name}

	case "trial_converted":
		trialID := "trial-" + shortID(st.r)
		if st.mem != nil {
			if id, planIdx, ok := st.mem.takeTrialBefore(st.start); ok {
				trialID, st.planIdx = id, planIdx // convert the trial that was actually started
			}
		}
		p := st.plan()
		return map[string]any{"trialId": trialID, "subscriptionId": "sub-" + st.user.id, "planId": p.id, "planName": p.name}

	case "subscription_started":
		p := st.plan()
		return map[string]any{"subscriptionId": "sub-" + st.user.id, "planId": p.id, "planName": p.name, "amount": p.amount, "currency": "USD"}

	case "invoice_paid":
		p := st.plan()
		return map[string]any{"invoiceId": "inv-" + shortID(st.r), "subscriptionId": "sub-" + st.user.id, "planId": p.id, "planName": p.name, "amount": p.amount, "currency": "USD"}

	case "click":
		props := map[string]any{
			"class": []string{"btn-primary", "btn-secondary", "btn-link", "card"}[st.r.IntN(4)],
			"id":    fmt.Sprintf("el-%04d", st.r.IntN(200)),
			"tag":   cssTags[st.r.IntN(len(cssTags))],
			"text":  clickTexts[st.r.IntN(len(clickTexts))],
			"x":     st.r.IntN(1920), "y": st.r.IntN(1080),
		}
		if props["tag"] == "A" {
			link := clickLinks[st.r.IntN(len(clickLinks))]
			props["text"], props["href"] = link.text, storeURL+link.path
		}
		if (props["tag"] == "A" || props["tag"] == "BUTTON") && props["text"] != "" {
			props["label"] = props["text"]
		}
		return props

	case "rage_click":
		// Paws are not a precision instrument.
		elements := []string{"#checkout-submit", "#treat-dispenser-demo", "#add-to-cart"}
		return map[string]any{
			"clickCount": 3 + st.r.IntN(5),
			"element":    elements[st.r.IntN(len(elements))],
			"x":          st.r.IntN(1920), "y": st.r.IntN(1080),
		}

	case "dead_click":
		elements := []string{"#apply-coupon", "#picture-of-ball-not-a-button"}
		return map[string]any{
			"element": elements[st.r.IntN(len(elements))],
			"text":    []string{"Apply", "Continue", "Submit", ""}[st.r.IntN(4)],
			"x":       st.r.IntN(1920), "y": st.r.IntN(1080),
		}

	case "scroll":
		percent := scrollDepth(st.r, st.prof.platform, st.page)
		return map[string]any{"percent": percent, "scrollY": percent * 50}

	case "error_occurred":
		codes := []struct{ code, severity string }{
			{"payment_declined", "warning"},
			{"inventory_sync_timeout", "error"},
			{"search_timeout", "warning"},
			{"500", "error"},
			{"network", "warning"},
			{"zoomies_interrupt", "warning"},
		}
		c := codes[st.r.IntN(len(codes))]
		for _, named := range codes {
			if named.code == stp.arg {
				c = named
			}
		}
		return map[string]any{"errorCode": c.code, "severity": c.severity, "unhandled": c.severity == "error"}

	case "app_install":
		src := map[string]string{"ios": "app_store", "android": "play_store"}[st.prof.platform]
		return map[string]any{"appVersion": st.appVersion, "installSource": src}

	case "app_open":
		return map[string]any{"cold_start_ms": coldStartMs(st.r, st.prof.platform, st.slowStart)}

	case "app_crashed":
		msgs := []string{
			"TooManySquirrelsException: viewport overflow",
			"SIGSEGV in ImageDecoder",
			"OutOfTreatsError: allocation failed",
		}
		return map[string]any{"errorMessage": msgs[st.r.IntN(len(msgs))]}

	default:
		// app_close, app_backgrounded, app_foregrounded, signup, signin,
		// signout, share and so on get no properties of their own here.
		return map[string]any{}
	}
}

// pageType names a web page for user-flow and per-page tiles. The labels are
// picked so each lands on its own colour in the dashboard FE.
func pageType(path string) string {
	switch {
	case path == "/":
		return "Home"
	case strings.HasPrefix(path, "/collections/"):
		return "Collections"
	case strings.HasPrefix(path, "/products/"):
		return "Product"
	case strings.HasPrefix(path, "/search"):
		return "Search"
	case path == "/cart":
		return "Cart"
	case path == "/checkout/confirmation":
		return "Confirmation"
	case strings.HasPrefix(path, "/checkout"):
		return "Checkout"
	case strings.HasPrefix(path, "/help"):
		return "Guide"
	case path == "/club":
		return "Club"
	default:
		return "Account"
	}
}

// landingStep picks where a web session lands from its channel: ads land on
// products and collections, email on collections, organic search on guides,
// AI products mostly on the pages their answers feature, and some direct visits
// on search. The rest keep the home page.
func landingStep(r *rand.Rand, medium, referrer string) step {
	if slices.ContainsFunc(aiReferrals, func(a aiReferral) bool { return a.referrer == referrer }) {
		return aiLandingStep(r)
	}

	var product, collection, guide, search float64
	switch {
	case medium == "cpc":
		product, collection = 0.55, 0.30
	case medium == "paid_social":
		product, collection = 0.55, 0.25
	case medium == "email":
		product, collection = 0.20, 0.60
	case medium != "":
		product, collection = 0.35, 0.30
	case strings.Contains(referrer, "google.") || strings.Contains(referrer, "bing.") || strings.Contains(referrer, "duckduckgo."):
		product, guide = 0.20, 0.50
	case referrer != "" && !strings.HasPrefix(referrer, storeURL):
		product, collection = 0.25, 0.15
	default:
		product, collection, search = 0.10, 0.25, 0.18
	}
	switch x := r.Float64(); {
	case x < product:
		return step{kind: "product_viewed"}
	case x < product+collection:
		return step{kind: "product_list_viewed"}
	case x < product+collection+guide:
		return step{kind: "help_article_viewed"}
	case x < product+collection+guide+search:
		return step{kind: "search"}
	default:
		return step{"page_view", "home"}
	}
}

// aiVisitShare of organic web sessions arrive from an AI product: about 3% of
// all web sessions outside promos.
const aiVisitShare = 0.04

type aiReferral struct {
	referrer  string
	utmSource string
	weight    int
}

var aiReferrals = []aiReferral{
	{"https://chatgpt.com/", "chatgpt.com", 65}, // ChatGPT tags its links utm_source=chatgpt.com
	{"https://www.perplexity.ai/", "", 15},
	{"https://gemini.google.com/", "", 10},
	{"https://claude.ai/", "", 6},
	{"https://copilot.microsoft.com/", "", 4},
}

var aiReferralWeights = func() []int {
	w := make([]int, len(aiReferrals))
	for i, a := range aiReferrals {
		w[i] = a.weight
	}
	return w
}()

// aiFeaturedPages are the pages AI answers fetch most and AI visitors land on.
var aiFeaturedPages = []step{
	{"help_article_viewed", "food-transition-guide"},
	{"help_article_viewed", "harness-sizing"},
	{"product_viewed", "no-pull-harness"},
	{"product_viewed", "orthopedic-memory-foam-bed"},
	{"product_viewed", "senior-turkey-and-sweet-potato-recipe"},
}

func stepPath(s step) string {
	if s.kind == "help_article_viewed" {
		return "/help/" + s.arg
	}
	return "/products/" + s.arg
}

func aiLandingStep(r *rand.Rand) step {
	switch x := r.Float64(); {
	case x < 0.75:
		return aiFeaturedPages[r.IntN(len(aiFeaturedPages))]
	case x < 0.90:
		return step{kind: "product_viewed"}
	default:
		return step{"page_view", "home"}
	}
}

// scrollDepth draws how far down a page a visitor scrolls: long guides get read,
// carts barely scroll.
func scrollDepth(r *rand.Rand, platform, path string) int {
	mean := 55.0
	if platform == "web" {
		mean = map[string]float64{
			"Guide": 74, "Club": 66, "Product": 60, "Collections": 52, "Search": 47,
			"Home": 41, "Account": 38, "Checkout": 34, "Cart": 29, "Confirmation": 25,
		}[pageType(path)]
	}
	return int(math.Max(0, math.Min(100, mean+r.NormFloat64()*15)))
}

func paymentMethod(r *rand.Rand, platform string) string {
	type option struct {
		name   string
		weight int
	}
	options := map[string][]option{
		"web":     {{"card", 55}, {"paypal", 20}, {"apple_pay", 15}, {"google_pay", 10}},
		"ios":     {{"apple_pay", 60}, {"card", 32}, {"paypal", 8}},
		"android": {{"google_pay", 55}, {"card", 38}, {"paypal", 7}},
	}[platform]
	if len(options) == 0 {
		return "card"
	}
	weights := make([]int, len(options))
	for i, o := range options {
		weights[i] = o.weight
	}
	return options[weightedIndexR(r, weights)].name
}

// coldStartMs is the time from tap to first screen. An app that was updated in
// the last 3 days starts about a third slower.
func coldStartMs(r *rand.Rand, platform string, updated bool) int {
	base := 700.0
	if platform == "android" {
		base = 1100
	}
	ms := base * (0.75 + 0.6*r.Float64())
	if updated {
		ms *= 1.35
	}
	return int(ms)
}

func (st *sessionState) pickProduct() *product {
	return st.showProduct(st.shop.pick(st.r))
}

// viewProduct shows the product with slug, or a weighted pick when slug names none.
func (st *sessionState) viewProduct(slug string) *product {
	if p, ok := st.shop.bySlug[slug]; ok {
		return st.showProduct(p)
	}
	return st.pickProduct()
}

func (st *sessionState) showProduct(p product) *product {
	st.product = &p
	if st.prof.platform == "web" {
		st.page = "/products/" + p.slug
		st.pageTitle = p.pageTitle()
	}
	return &p
}

func (st *sessionState) currentProduct() *product {
	if st.product == nil {
		return st.pickProduct()
	}
	return st.product
}

// ensureCart guarantees a non-empty cart for journeys that enter the funnel
// mid-way. A previously abandoned cart is adopted when one exists (push
// recovery and organic cart returns resume the cart the user actually left);
// otherwise a fresh one-line cart is created.
func (st *sessionState) ensureCart() {
	if len(st.cart) > 0 {
		return
	}
	if st.mem != nil {
		if cart, ok := st.mem.takeAbandonedCartBefore(st.start); ok {
			st.cart = cart
			return
		}
	}
	st.cart = append(st.cart, cartLine{p: *st.currentProduct(), qty: 1})
}

func (st *sessionState) ensureCartID() string {
	if st.cartID == "" {
		st.cartID = "cart-" + shortID(st.r)
	}
	return st.cartID
}

func (st *sessionState) cartTotal() float64 {
	var total float64
	for _, l := range st.cart {
		total += l.p.price * float64(l.qty)
	}
	return round2(total)
}

func (st *sessionState) cartCount() int {
	n := 0
	for _, l := range st.cart {
		n += l.qty
	}
	return n
}

func (st *sessionState) videoID() string {
	return "vid-" + st.currentProduct().id
}

// plan picks a Pug Club tier once per session so its trial, subscription
// and invoice events agree on plan and amount.
func (st *sessionState) plan() clubPlan {
	if st.planIdx == 0 {
		weights := make([]int, len(clubPlans))
		for i, p := range clubPlans {
			weights[i] = p.weight
		}
		st.planIdx = weightedIndexR(st.r, weights) + 1
	}
	return clubPlans[st.planIdx-1]
}
