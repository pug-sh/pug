package seed

import (
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func testScript(size float64) *Script {
	return &Script{ProjectID: "proj", Start: cycleStart(18), Size: size}
}

func testWorld(t *testing.T, s *Script) *world {
	t.Helper()
	w, err := newWorld(s)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func testStream(t *testing.T, s *Script, at time.Time) *Stream {
	t.Helper()
	st, err := s.From(at)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// eachCycle runs do for n cycles from the first on, side by side.
func eachCycle(first, n int, do func(c int)) {
	var wg sync.WaitGroup
	turns := make(chan struct{}, runtime.GOMAXPROCS(0))
	for c := first; c < first+n; c++ {
		wg.Go(func() {
			turns <- struct{}{}
			defer func() { <-turns }()
			do(c)
		})
	}
	wg.Wait()
}

// TestLives goes through whole lives, and holds each to what can happen to somebody at a shop.
func TestLives(t *testing.T) {
	s := testScript(0.4)
	w := testWorld(t, s)
	type release struct {
		name string
		out  time.Time
	}
	var releases []release
	for c := range 40 {
		for _, h := range happeningsIn(c) {
			if h.kind == versionOut {
				releases = append(releases, release{h.name, h.start})
			}
		}
	}
	wrong := map[string]bool{}
	bad := func(p *person, v *visit, what string) {
		if !wrong[what] {
			wrong[what] = true
			t.Errorf("%s, on visit %d at %s: %s", p.id(), v.n, v.at.Format(time.DateTime), what)
		}
	}
	seen := map[string]int{}
	for day := dayOf(s.Start.Add(-20 * oneDay)); day < dayOf(s.Start.Add(120*oneDay)); day++ {
		for place := range w.crowd(day).size() {
			p := w.person(day, place)
			var last time.Time
			var signedUp, tried, member bool
			var known *visit                     // the first one that the shop knows them on
			versions := map[*deviceProfile]int{} // the app's on each phone, as an index into releases
			for i, v := range w.life(p) {
				app, down := isApp(v.device.platform), w.during(v.at, shopDown) != nil
				has := func(kind string) bool { return does(v.steps, kind) }
				check := func(ok bool, what string) {
					if !ok {
						bad(p, &v, what)
					}
				}
				check(v.day == day && v.place == place && v.n == i, "isn't numbered as the person's")
				check(i == 0 || v.at.Sub(last) >= pause, "comes too soon after the last one")
				check(v.at.Sub(p.first) <= p.stays+followUps, "comes after the person has gone")
				check(slices.Contains(p.devices, v.device) || v.earlier != nil && !app, "is on another device")
				check(v.member == member, "doesn't know whether they're in the Club")
				last = v.at
				if v.earlier == nil && v.device != p.devices[0] {
					seen["comes with another device"]++
				}

				if app {
					have, had := versions[v.device]
					i := slices.IndexFunc(releases, func(r release) bool { return r.name == v.version })
					check(i >= 0 && !releases[i].out.After(v.at), "has a version that isn't out")
					check(!had || i >= have, "has an older version than before")
					check(had != (v.steps[0].kind == "app_install"), "installs the app a second time, or not at all")
					check(had || !has("app_crashed"), "crashes when it is new")
					check(had || !has("notification_received"), "gets a push from an app they don't have")
					check(!has("page_view"), "sees a page of the website in the app")
					newest := releases[slices.IndexFunc(releases, func(r release) bool { return r.out.After(v.at) })-1].name
					check(had || v.version == newest, "installs an old version")
					if v.version != newest {
						seen["hasn't updated yet"]++
					}
					check(v.from == nil && v.campaign == "" && v.landing == step{}, "comes to the app as to the website")
					versions[v.device] = i
					seen["updates"] += min(max(i-have, 0), 1)
				} else {
					check(v.version == "" && v.from != nil && !has("app_open"), "comes to the website as to the app")
					check(v.landing == step{} || v.steps[0] == step{"page_view", "home"}, "lands on two pages")
					ad := v.from.medium == "cpc" || v.from.medium == "paid_social"
					check(!ad || slices.Contains([]string{"US", "GB", "CA", "AU"}, p.geo.country), "sees an ad where there are none")
					check(!ad || w.during(v.at, adsOff) == nil, "comes by an ad while there are none")
					ai := slices.ContainsFunc(aiReferrals, func(a aiReferral) bool { return a.referrer == v.from.referrer })
					check(!ai || v.at.Sub(s.Start) >= 40*oneDay, "comes from an AI product too early")
					if strings.Contains(v.campaign, "sale") || v.campaign == slugOf("Treat week") {
						sale := w.during(v.at, onSale)
						check(sale != nil && v.campaign == slugOf(sale.name), "comes for a sale that isn't on")
						seen["comes for a sale"]++
					}
					check(w.during(v.at, cardsFail) == nil || !has("purchase") && !has("trial_converted"), "pays while cards fail")
					seen["ads"] += min(len(v.campaign), 1)
				}
				if down {
					check(has("error_occurred") && len(v.steps) <= 3 && v.landing == step{}, "gets more than an error while the shop is down")
					seen["finds the shop down"]++
				}

				check(!has("signup") || !signedUp, "signs up again")
				signedUp = signedUp || has("signup")
				check(!has("trial_started") || signedUp && !tried && !member, "tries the Club without an account, or again")
				tried = tried || has("trial_started")
				check(!has("trial_converted") || v.earlier != nil && does(v.earlier.steps, "trial_started"), "converts no trial")
				check(!has("order_refunded") || v.earlier != nil && does(v.earlier.steps, "purchase"), "sends back no order")
				check(!has("notification_received") || app && signedUp, "gets a push without an account")
				check(!has("signin") && !has("nps_submitted") && !has("feedback_submitted") || signedUp, "uses an account they don't have")
				if v.earlier != nil {
					check(v.earlier.at.Before(v.at) && v.earlier.n < v.n, "comes before the visit it comes of")
				}
				member = member || has("subscription_started")

				if known == nil && signedUp && !v.at.Before(s.Start) {
					known = &v
				}
				check((v.known == nil) == (known == nil) && (known == nil || v.known.at.Equal(known.at)), "is known since a wrong visit")
				if has("trial_converted") && v.earlier != nil && v.earlier.n == 0 && v.n > 1 {
					seen["comes again while the first visit's trial lasts"]++
				}
				for _, kind := range []string{"signup", "trial_started", "subscription_started", "purchase", "order_refunded", "app_install"} {
					if has(kind) {
						seen[kind]++
					}
				}
				if v.steps[0] == (step{"notification_received", "abandoned-cart"}) {
					check(v.earlier != nil && does(v.earlier.steps, "add_to_cart") && v.earlier.device == v.device, "is reminded of no cart")
					seen["reminded"]++
				}
				if v.steps[0] == (step{"notification_received", "new-arrivals"}) {
					check(w.during(v.at, productOut) != nil, "is told of no new product")
					seen["told of a new product"]++
				}
			}
			seen["people"]++
		}
	}
	for _, what := range []string{
		"updates", "ads", "finds the shop down", "signup", "trial_started", "subscription_started", "purchase", "order_refunded", "app_install",
		"reminded", "told of a new product", "hasn't updated yet", "comes for a sale", "comes with another device",
		"comes again while the first visit's trial lasts",
	} {
		if seen[what] < 10 {
			t.Errorf("%q came up %d times among %d people, so the test says little about it", what, seen[what], seen["people"])
		}
	}
	// 45 of 100 are to join when their trial ends, whether or not they come for other things before and after that.
	if joined, tried := seen["subscription_started"], seen["trial_started"]; 100*joined < 30*tried || 100*joined > 60*tried {
		t.Errorf("%d of %d people who try the Club join it", joined, tried)
	}
}

// TestVisitsToComeAreInOrder looks at what somebody has before them when their first visit is over. What comes of that visit, such as the
// end of a trial, waits among the others by then, and any that belong before it would be lost behind it.
func TestVisitsToComeAreInOrder(t *testing.T) {
	w, before := testWorld(t, testScript(1)), 0
	for day := dayOf(cycleStart(20)); day < dayOf(cycleStart(21)); day++ {
		for place := range w.crowd(day).size() {
			l := &life{w: w, p: w.person(day, place), installed: map[*deviceProfile]time.Time{}}
			l.come(due{at: l.p.first})
			if len(l.visits) == 0 {
				continue
			}
			follows := len(l.due) > 0
			l.plan()
			if !slices.IsSortedFunc(l.due, func(a, b due) int { return a.at.Compare(b.at) }) {
				t.Fatalf("%s has %d visits before them, and they aren't in order", l.p.id(), len(l.due))
			}
			if follows && l.due[0].why == ofThemselves {
				before++
			}
		}
	}
	if before < 10 {
		t.Errorf("only %d people come before what follows from their first visit, so the test says little", before)
	}
}

// TestNobodyStaysAsLongAsThePause makes sure that two visits of somebody never overlap, and that a stream that begins in the middle
// goes far enough back.
func TestNobodyStaysAsLongAsThePause(t *testing.T) {
	journeys := slices.Concat(webJourneys, appJourneys, []journeyDef{webSignupJourney, appInstallJourney, {name: "signup-trial", steps: signupTrialSteps}})
	for _, j := range journeys {
		steps := time.Duration(len(j.steps) + 1) // with app_install
		if longest := steps * (102 + 4) * time.Second; longest >= pause {
			t.Errorf("%s can take %s, and the next visit comes after %s", j.name, longest, pause)
		}
	}
}

// TestReaders checks who comes from each site: how many, where they land, and how many of them sign up, which is what tells the
// sites apart on the Notes page.
func TestReaders(t *testing.T) {
	s := testScript(1)
	type total struct{ expected, came, signedUp, back float64 }
	totals := make([]total, len(sites))
	w := testWorld(t, s)
	for c := 18; c < 42; c++ {
		for _, h := range w.happenings(c) {
			if h.kind != siteSends {
				continue
			}
			day := dayOf(h.start)
			crowd := w.crowd(day)
			sum := &totals[slices.IndexFunc(sites, func(o site) bool { return o.links[0] == h.site.links[0] })]
			sum.expected += h.factor * math.Sqrt(w.growth(dayStart(day)))
			for place := crowd.usual; place < crowd.size(); place++ {
				visits := w.life(w.person(day, place))
				if len(visits) == 0 {
					continue
				}
				first := visits[0]
				if after := first.at.Sub(h.start); after < 0 || after > 60*time.Hour || first.from.referrer != h.site.links[0].referrer {
					t.Fatalf("a reader comes %s after %s begins to send people, from %q", after, h.site.links[0].referrer, first.from.referrer)
				}
				if w.during(first.at, shopDown) == nil && first.steps[0] == (step{"page_view", "home"}) && first.landing != h.site.landing {
					t.Fatalf("a reader of %s lands on %v", h.site.links[0].referrer, first.landing)
				}
				sum.came++
				if does(first.steps, "signup") {
					sum.signedUp++
				}
				if len(visits) > 1 {
					sum.back++
				}
			}
		}
	}
	for i, sum := range totals {
		name := sites[i].links[0].referrer
		if sum.came < 0.97*sum.expected || sum.came > sum.expected {
			t.Errorf("%s sent %.0f people, want about %.0f", name, sum.came, sum.expected)
		}
		if share := sum.signedUp / sum.came; math.Abs(share-sites[i].signup) > 0.25*sites[i].signup {
			t.Errorf("%.3f of the readers of %s signed up, want about %.3f", share, name, sites[i].signup)
		}
		if share := sum.back / sum.came; math.Abs(share-sites[i].stay) > 0.25*sites[i].stay+0.03 {
			t.Errorf("%.2f of the readers of %s came back, want about %.2f", share, name, sites[i].stay)
		}
	}
}

// TestShopGrowsEvenly holds the boards' first number, a month against the one before, to what a growing shop shows, on every day of
// two years. For that, a sale that draws more people may not bring more orders than the others. It also lets AI products send more and
// more of the visitors for half a year.
func TestShopGrowsEvenly(t *testing.T) {
	s := testScript(0.3)
	const cycles = 25
	var orders, visits, fromAI [30 * cycles]int // by day
	var mu sync.Mutex
	eachCycle(18-15, cycles+15, func(c int) { // some who came 15 cycles before still do
		w, err := newWorld(s)
		if err != nil {
			t.Error(err)
			return
		}
		for day := dayOf(cycleStart(c)); day < dayOf(cycleStart(c+1)); day++ {
			for place := range w.crowd(day).size() {
				for _, v := range w.life(w.person(day, place)) {
					on := dayOf(v.at) - dayOf(s.Start)
					if on < 0 || on >= len(orders) {
						continue
					}
					mu.Lock()
					visits[on]++
					if does(v.steps, "purchase") {
						orders[on]++
					}
					if v.from != nil && slices.ContainsFunc(aiReferrals, func(a aiReferral) bool { return a.referrer == v.from.referrer }) {
						fromAI[on]++
					}
					mu.Unlock()
				}
			}
		}
	})
	sum := func(days []int) (n float64) {
		for _, d := range days {
			n += float64(d)
		}
		return n
	}
	for day := 60; day <= len(orders); day++ {
		if change := sum(orders[day-30:day])/sum(orders[day-60:day-30]) - 1; change < -0.15 || change > 0.35 {
			t.Errorf("30 days on day %d have %+.0f%% orders against the 30 before", day, 100*change)
		}
	}

	var big, small, bigs, smalls float64 // orders in a day of a sale against one without, summed over the sales
	for c := range cycles {
		month := orders[30*c : 30*c+30]
		sale := sum(month[10:15]) / 5
		ratio := sale / ((sum(month) - 5*sale) / 25)
		if c%3 == 18%3+2 { // its factor is 1.62 at least, and that of the others 1.34 at most
			big, bigs = big+ratio, bigs+1
		} else {
			small, smalls = small+ratio, smalls+1
		}
	}
	if big/bigs > 1.15*small/smalls {
		t.Errorf("a day of a sale that draws more people has %.2f times the orders of another day, and one of the other sales %.2f times", big/bigs, small/smalls)
	}

	share := func(from, until int) float64 { return sum(fromAI[from:until]) / sum(visits[from:until]) }
	if first, later, last := share(40, 80), share(180, 360), share(540, 720); later < 1.15*first || last > 1.15*later {
		t.Errorf("AI products send %.4f of the visitors at first, %.4f after half a year, and %.4f a year later", first, later, last)
	}
}

// TestShopLevelsOff keeps a demo that runs for years at a size its server can hold.
func TestShopLevelsOff(t *testing.T) {
	w := testWorld(t, testScript(1))
	for years, want := range map[int][2]float64{0: {1, 1}, 1: {2, 2.6}, 10: {5, 8}} {
		if g := w.growth(w.script.Start.AddDate(years, 0, 0)); g < want[0] || g > want[1] {
			t.Errorf("after %d years the shop is %.1f times as big, want %.1f to %.1f", years, g, want[0], want[1])
		}
	}
}

// TestNewcomers counts who comes for the first time while there is a sale, and while the shop is down.
func TestNewcomers(t *testing.T) {
	w := testWorld(t, testScript(1))
	var inSale, before, down, came float64
	for c := 18; c < 18+12; c++ {
		for _, h := range w.happenings(c) {
			switch h.kind {
			case onSale:
				for day := dayOf(h.start); day < dayOf(h.end); day++ {
					inSale += float64(w.crowd(day).usual)
					before += float64(w.crowd(day - 7).usual)
				}
			case shopDown:
				day := dayOf(h.start)
				for place := range w.crowd(day).size() {
					if p := w.person(day, place); !p.first.Before(h.start) && p.first.Before(h.end) {
						down++
						if len(w.life(p)) > 0 {
							came++
						}
					}
				}
			case siteSends, productOut, versionOut, cardsFail, adsOff:
			}
		}
	}
	if inSale < 1.25*before {
		t.Errorf("%.0f people come for the first time in a sale, and %.0f in the week before", inSale, before)
	}
	if came == 0 || came > 0.15*down {
		t.Errorf("%.0f of %.0f people come for the first time although the shop is down", came, down)
	}
}

// TestHabitThatHelps leaves something to find for whoever asks what makes people come back: an account does, and a product saved on
// the first visit, but not a help article.
func TestHabitThatHelps(t *testing.T) {
	w := testWorld(t, testScript(1))
	type group struct{ all, back float64 }
	groups := map[string]*group{"signup": {}, "wishlist_added": {}, "help_article_viewed": {}, "": {}}
	for day := dayOf(cycleStart(20)); day < dayOf(cycleStart(26)); day++ {
		for place := range w.crowd(day).usual {
			visits := w.life(w.person(day, place))
			if len(visits) == 0 {
				continue
			}
			var g *group
			switch first := visits[0]; {
			case does(first.steps, "signup"):
				g = groups["signup"]
			case does(first.steps, "wishlist_added"):
				g = groups["wishlist_added"]
			case does(first.steps, "help_article_viewed") || first.landing.kind == "help_article_viewed":
				g = groups["help_article_viewed"]
			default:
				g = groups[""]
			}
			g.all++
			if len(visits) > 1 && visits[1].at.Sub(visits[0].at) < 14*oneDay {
				g.back++
			}
		}
	}
	share := func(kind string) float64 { return groups[kind].back / groups[kind].all }
	if known, others := share("signup"), share(""); known < 1.5*others {
		t.Errorf("%.2f of those who sign up come back, and %.2f of the others", known, others)
	}
	if saved, others := share("wishlist_added"), share(""); saved < 1.4*others {
		t.Errorf("%.2f of those who save a product come back, and %.2f of the others", saved, others)
	}
	if read, others := share("help_article_viewed"), share(""); math.Abs(read-others) > 0.1*others {
		t.Errorf("%.2f of those who read a help article come back, and %.2f of the others", read, others)
	}
}

// topOfRange is a source whose numbers are the biggest there are.
type topOfRange struct{}

func (topOfRange) Uint64() uint64 { return math.MaxUint64 }

// TestPick draws the biggest number, too: what is left of the weights then is a rounding error, and may not go to an item without one.
func TestPick(t *testing.T) {
	weights := []float64{0.1, 0.2, 0.3, 0}
	weight := func(w *float64) float64 { return *w }
	if got := pick(rand.New(topOfRange{}), weights, weight); got != &weights[2] {
		t.Errorf("the biggest draw picks the item of weight %v, want 0.3", *got)
	}
	r, n := rand.New(rand.NewPCG(1, 2)), map[float64]float64{}
	for range 60_000 {
		n[*pick(r, weights, weight)]++
	}
	for _, w := range weights {
		if math.Abs(n[w]-w*100_000) > 1000 {
			t.Errorf("weight %v came up %v times in 60000, want about %v", w, n[w], w*100_000)
		}
	}
}

// TestTopPull holds the constants that visits are drawn below to what they say. Above them, busy hours would be cut off.
func TestTopPull(t *testing.T) {
	var sale float64
	for c := range 200 {
		for _, h := range happeningsIn(c) {
			if h.kind == onSale {
				sale = max(sale, h.factor)
			}
		}
	}
	hour, weekday := slices.Max(hourShape[:]), slices.Max(weekShape[:])
	if hour > topHour {
		t.Errorf("an hour is %.3f times as busy as others, above %.2f", hour, topHour)
	}
	if pull := hour * weekday * (1 + topNoise) * sale; pull > topPull {
		t.Errorf("the busiest hour of a sale pulls %.3f, above %.2f", pull, topPull)
	}
}

// TestPeopleSleep checks that visits follow the clock where somebody lives, and not the server's.
func TestPeopleSleep(t *testing.T) {
	w := testWorld(t, testScript(0.5))
	type count struct{ night, all int }
	counts := map[string]*count{}
	for _, v := range w.visitsIn(cycleStart(20), cycleStart(21)) {
		p := w.person(v.day, v.place)
		c := counts[p.geo.timezone]
		if c == nil {
			c = &count{}
			counts[p.geo.timezone] = c
		}
		c.all++
		if hour := v.at.In(w.zones[p.geo.timezone]).Hour(); hour >= 1 && hour < 6 {
			c.night++
		}
	}
	var enough int
	for zone, c := range counts {
		if c.all < 300 {
			continue
		}
		enough++
		if share := float64(c.night) / float64(c.all); share > 0.12 {
			t.Errorf("%.0f%% of the visits in %s are between 1 and 6 at night", 100*share, zone)
		}
	}
	if enough < 5 {
		t.Errorf("only %d time zones have enough visits to tell", enough)
	}
}
