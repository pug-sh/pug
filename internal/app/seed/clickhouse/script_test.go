package seed

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/crawler"
)

// TestStreamInPieces plays 40 days at once, in pieces, and from the middle on. All of them are to say the same, since a restart of
// the worker goes on from the time of the newest event, and the live demo asks every few seconds.
func TestStreamInPieces(t *testing.T) {
	s := testScript(0.05)
	s.Start = cycleStart(20)
	end := s.Start.Add(40 * oneDay)
	whole := s.From(t.Context(), s.Start).Until(end)
	same := func(name string, from time.Time, pieces []Part) {
		t.Helper()
		first := slices.IndexFunc(whole.Events, func(e LiveEvent) bool { return !e.OccurTime.Before(from) })
		want := whole.Events[first:]
		var n int
		profiles := map[string]LiveProfile{}
		for _, piece := range pieces {
			for _, e := range piece.Events {
				if n >= len(want) {
					t.Fatalf("%s: more than the %d events of the whole", name, len(want))
				}
				if w := want[n]; e.EventID != w.EventID || e.DistinctID != w.DistinctID || e.SessionID != w.SessionID || e.Kind != w.Kind || e.OccurTime != w.OccurTime ||
					!maps.Equal(e.AutoProperties, w.AutoProperties) || !maps.Equal(e.CustomProperties, w.CustomProperties) {
					t.Fatalf("%s: event %d of %d differs: %s", name, n, len(want), cmp.Diff(want[n], e))
				}
				n++
			}
			for _, p := range piece.Profiles {
				profiles[p.ID] = p
			}
		}
		if n != len(want) {
			t.Errorf("%s: %d events, want %d", name, n, len(want))
		}
		wantProfiles := map[string]LiveProfile{}
		for _, p := range whole.Profiles {
			if !p.UpdateTime.Before(from) {
				wantProfiles[p.ID] = p
			}
		}
		if diff := cmp.Diff(wantProfiles, profiles); diff != "" {
			t.Errorf("%s: other profiles: %.2000s", name, diff)
		}
	}

	r := rand.New(rand.NewPCG(1, 2))
	st := s.From(t.Context(), s.Start)
	if first := st.visits[0].at; first.Before(s.Start) {
		t.Errorf("the history begins at %s, in the middle of a visit from %s", s.Start, first)
	}
	pieces := []Part{st.Until(s.Start)}
	for at := s.Start; at.Before(end); {
		at = at.Add(days(math.Exp(2*r.NormFloat64()) / 8)) // from seconds to days, 3 hours in the middle
		if at.After(end) {
			at = end
		}
		pieces = append(pieces, st.Until(at), st.Until(at))
	}
	same(fmt.Sprintf("in %d pieces", len(pieces)), s.Start, pieces)

	signup := whole.Profiles[len(whole.Profiles)/2].UpdateTime.Sub(s.Start)
	for _, after := range []time.Duration{20 * time.Minute, signup + time.Minute, 29*oneDay + 23*time.Hour + 50*time.Minute, 30 * oneDay, 36*oneDay + 7*time.Hour} {
		from := s.Start.Add(after)
		same(fmt.Sprintf("from %s on", after), from, []Part{s.From(t.Context(), from).Until(end)})
	}
}

// TestScriptEvents checks what the tables and the worker count on in every event: an id of its own that no stranger's event has, a
// time that the table keeps, and that a visit ends.
func TestScriptEvents(t *testing.T) {
	s := testScript(0.05)
	from := s.Start.Add(100 * oneDay)
	part := s.From(t.Context(), from).Until(from.Add(20 * oneDay))
	other := *s
	other.ProjectID = "other"
	others, theirs := map[string]bool{}, 0
	for _, e := range other.From(t.Context(), from).Until(from.Add(20 * oneDay)).Events {
		others[e.EventID] = true
		if e.Kind != "crawler_request" {
			theirs++
		}
	}

	ids, starts, people := map[string]bool{}, map[string]time.Time{}, map[string]string{}
	last := from
	for _, e := range part.Events {
		if id, err := uuid.Parse(e.EventID); err != nil || id.Version() != 5 || ids[e.EventID] || others[e.EventID] {
			t.Fatalf("event id %q is no UUID of version 5, or is there twice, or in another project", e.EventID)
		}
		ids[e.EventID] = true
		if e.OccurTime.Before(last) || !e.OccurTime.Equal(e.OccurTime.Truncate(time.Millisecond)) {
			t.Fatalf("a %s at %s comes after one at %s", e.Kind, e.OccurTime.Format(time.RFC3339Nano), last.Format(time.RFC3339Nano))
		}
		last = e.OccurTime
		if e.Kind == "crawler_request" {
			continue
		}
		if _, ok := starts[e.SessionID]; !ok {
			starts[e.SessionID], people[e.SessionID] = e.OccurTime, e.DistinctID
		}
		if took := e.OccurTime.Sub(starts[e.SessionID]); took >= pause || people[e.SessionID] != e.DistinctID {
			t.Fatalf("session %s of %s has a %s by %s after %s", e.SessionID, people[e.SessionID], e.Kind, e.DistinctID, took)
		}
	}
	robots, crawlers := 0, 0
	for _, e := range part.Events {
		switch {
		case strings.HasPrefix(e.DistinctID, "bot-"):
			robots++
		case e.Kind == "crawler_request":
			crawlers++
		case !strings.HasPrefix(e.DistinctID, "user-"):
			t.Fatalf("a %s by %q", e.Kind, e.DistinctID)
		}
	}
	if share := float64(robots) / float64(len(part.Events)); share < 0.005 || share > 0.03 || crawlers < 100 {
		t.Errorf("%d events of robots and %d crawler requests among %d", robots, crawlers, len(part.Events))
	}
	if n := len(part.Events) - crawlers; theirs != n {
		t.Errorf("another project's visitors have %d events, want the same %d", theirs, n)
	}
}

// TestSessionShowsItsVisit finds in the events what was decided for their visit: who comes, by what way, where they land, and with
// which version of the app.
func TestSessionShowsItsVisit(t *testing.T) {
	w := newWorld(t.Context(), testScript(0.1))
	names, landed, members := map[string]any{}, 0, 0
	var starts, opened [2]float64 // how long the app takes to open on Android, in all, and how often: usually, and after an update
	for _, v := range w.visitsIn(cycleStart(20), cycleStart(22)) {
		p := w.person(v.day, v.place)
		want := map[string]any{"$appVersion": nil, "$utmSource": nil, "$utmMedium": nil, "$utmCampaign": nil, "$utmTerm": nil, "$utmContent": nil, "$referrer": nil}
		set := func(name, value string) {
			if value != "" {
				want[name] = value
			}
		}
		set("$appVersion", v.version)
		set("$utmCampaign", v.campaign)
		if v.from != nil {
			set("$utmSource", v.from.source)
			set("$utmMedium", v.from.medium)
			set("$utmTerm", v.from.term)
			set("$utmContent", v.from.content)
			set("$referrer", v.from.referrer)
		}
		events := w.session(&v, &userMemory{})
		for i, e := range events {
			if e.distinctID != p.id() || i == 0 && !e.occurTime.Equal(v.at) {
				t.Fatalf("a visit of %s at %s has a %s of %s at %s", p.id(), v.at, e.kind, e.distinctID, e.occurTime)
			}
			for name, value := range want {
				if e.autoProperties[name] != value {
					t.Fatalf("a %s of %s has %s = %v, want %v", e.kind, p.id(), name, e.autoProperties[name], value)
				}
			}
			switch c := e.customProperties; e.kind {
			case "app_install":
				if c["appVersion"] != v.version {
					t.Fatalf("version %q is installed as %v", v.version, c["appVersion"])
				}
			case "app_open":
				if e.autoProperties["$platform"] == "android" {
					i := 0
					if v.justUpdated {
						i = 1
					}
					starts[i], opened[i] = starts[i]+float64(c["cold_start_ms"].(int)), opened[i]+1
				}
			case "add_to_cart":
				if c["price"].(float64) > 30 && c["quantity"].(int) > 2 {
					t.Fatalf("%s puts %v things of $%v in the cart", p.id(), c["quantity"], c["price"])
				}
			case "purchase":
				if member := c["membership"] == "Member"; member != v.member {
					t.Fatalf("%s orders as a %v, and their being in the Club is %v", p.id(), c["membership"], v.member)
				} else if member {
					members++
				}
			}
		}
		if v.landing.arg != "" && v.landing.kind != "page_view" {
			landed++
			if path := events[0].autoProperties["$pathname"]; path != stepPath(v.landing) {
				t.Fatalf("a visit begins on %v, want %s", path, stepPath(v.landing))
			}
		}
		if !v.known.IsZero() {
			name := v.profile(p).Properties["name"]
			if before, ok := names[p.id()]; ok && before != name {
				t.Fatalf("%s was %v, and is %v now", p.id(), before, name)
			}
			names[p.id()] = name
		}
	}
	if landed < 50 || members == 0 {
		t.Errorf("only %d visits begin on a certain page, and %d orders are by members of the Club", landed, members)
	}
	if usual, after := starts[0]/opened[0], starts[1]/opened[1]; after < 1.2*usual {
		t.Errorf("the app takes %.0f ms to open after an update, and usually %.0f", after, usual)
	}
}

// TestScriptCrawlers holds the crawlers to the shop's size, and lets those that fetch pages for an answer come more often for half a
// year.
func TestScriptCrawlers(t *testing.T) {
	week := func(size float64, after int) (answers, others float64) {
		st := &Stream{w: newWorld(t.Context(), testScript(size))}
		for day := range 7 {
			st.day = st.w.script.Start.AddDate(0, 0, after+day)
			for _, e := range st.crawlers() {
				if e.autoProperties[autoprop.PropCrawlerCategory] == string(crawler.CategoryAnswers) {
					answers++
				} else {
					others++
				}
			}
		}
		return answers, others
	}
	answers, others := week(1, 0)
	for _, tt := range []struct {
		name                string
		size                float64
		after               int
		wantMore, wantOther float64
	}{{"half the size", 0.5, 0, 0.5, 0.5}, {"half a year later", 1, 26 * 7, 1.58, 1}, {"a year later", 1, 52 * 7, 1.58, 1}} {
		a, o := week(tt.size, tt.after)
		if a/answers < 0.9*tt.wantMore || a/answers > 1.1*tt.wantMore || o/others < 0.9*tt.wantOther || o/others > 1.1*tt.wantOther {
			t.Errorf("%s: %.2f times the requests for answers and %.2f times the others, want %.2f and %.2f", tt.name, a/answers, o/others, tt.wantMore, tt.wantOther)
		}
	}
}

// TestStoredPeople reads the events back by person, as the app shows them: the same phone in the same place on every visit, a refund of
// the order they placed, and a profile for whoever signed up and nobody else.
func TestStoredPeople(t *testing.T) {
	s := testScript(0.1)
	s.Start = cycleStart(20)
	part := s.From(t.Context(), s.Start).Until(s.Start.Add(60 * oneDay))
	type somebody struct {
		places, phones   map[string]bool
		signedUp, joined time.Time
		orders           map[string]float64 // what they paid, by order
		trials           map[string]string  // the plan, by trial
		cart             map[string]bool    // the products they ever put in one
	}
	people := map[string]*somebody{}
	counts := map[string]int{}
	for _, e := range part.Events {
		if !strings.HasPrefix(e.DistinctID, "user-") {
			continue
		}
		p := people[e.DistinctID]
		if p == nil {
			p = &somebody{places: map[string]bool{}, phones: map[string]bool{}, orders: map[string]float64{}, trials: map[string]string{}, cart: map[string]bool{}}
			people[e.DistinctID] = p
		}
		a, c := e.AutoProperties, e.CustomProperties
		p.places[fmt.Sprint(a["$city"], a["$latitude"], a["$longitude"], a["$locale"])] = true
		p.phones[fmt.Sprint(a["$platform"], a["$os"], a["$osVersion"], a["$device"], a["$browser"], a["$browserVersion"], a["$screenWidth"])] = true
		switch e.Kind {
		case "signup":
			p.signedUp = e.OccurTime
		case "subscription_started":
			p.joined = e.OccurTime
		case "add_to_cart":
			p.cart[c["productId"].(string)] = true
		case "purchase":
			p.orders[c["orderId"].(string)] = c["amount"].(float64)
			if c["quantity"].(int) < 1 || c["amount"].(float64) > 1000 {
				t.Errorf("%s pays %v for %v things", e.DistinctID, c["amount"], c["quantity"])
			}
			if a["$utmSource"] == nil && a["$platform"] != "web" && !p.cart[c["productId"].(string)] {
				counts["orders of what was in no cart"]++ // of a cart from before the first day, at most
			}
		case "order_refunded":
			if paid, ok := p.orders[c["orderId"].(string)]; ok && paid == c["amount"] {
				counts["refunds"]++
			} else {
				counts["refunds of unknown orders"]++
			}
		case "trial_started":
			p.trials[c["trialId"].(string)] = c["planId"].(string)
		case "trial_converted":
			if plan, ok := p.trials[c["trialId"].(string)]; ok && plan == c["planId"] {
				counts["conversions"]++
			} else {
				counts["conversions of unknown trials"]++
			}
		}
	}
	for id, p := range people {
		if len(p.places) != 1 || len(p.phones) > 3 {
			t.Fatalf("%s comes from %v with %v", id, slices.Collect(maps.Keys(p.places)), slices.Collect(maps.Keys(p.phones)))
		}
	}
	// Some of the history's first refunds and conversions are of orders and trials from before it.
	for _, what := range []string{"refunds", "conversions"} {
		unknown := counts[map[string]string{"refunds": "refunds of unknown orders", "conversions": "conversions of unknown trials"}[what]]
		if counts[what] < 5 || 3*unknown > counts[what] {
			t.Errorf("%d %s of what somebody has, and %d of what they don't", counts[what], what, unknown)
		}
	}
	if n := counts["orders of what was in no cart"]; n > 3 {
		t.Errorf("%d orders in the app of what was in no cart", n)
	}

	profiles := map[string]LiveProfile{}
	external := map[string]bool{}
	for _, p := range part.Profiles {
		profiles[p.ID] = p
		external[p.ExternalID] = true
		who := people[p.ID]
		if who == nil {
			t.Fatalf("%s has a profile and no event", p.ID)
		}
		if !strings.HasPrefix(p.ExternalID, "cust_") || p.Properties["name"] == "" || p.UpdateTime.Before(p.CreateTime) {
			t.Fatalf("profile %+v", p)
		}
		if member := p.Properties["pug_club"] == true; !who.joined.IsZero() && !member || who.joined.IsZero() && member && !who.signedUp.IsZero() {
			t.Errorf("the profile of %s says pug_club = %v, and they joined at %s", p.ID, member, who.joined)
		}
		if !who.signedUp.IsZero() && (p.CreateTime.After(who.signedUp) || who.signedUp.Sub(p.CreateTime) > pause) {
			t.Errorf("%s signed up at %s and is known since %s", p.ID, who.signedUp, p.CreateTime)
		}
	}
	if len(external) != len(profiles) || len(profiles) < 100 {
		t.Errorf("%d ids of the shop's own for %d profiles", len(external), len(profiles))
	}
	for id, p := range people {
		if _, ok := profiles[id]; !p.signedUp.IsZero() && !ok {
			t.Fatalf("%s signed up and has no profile", id)
		}
	}
}

// TestScriptShowsItsDays reads half a year of events by the hour, with each kind of day at least twice, and looks for what the
// calendar says happened.
func TestScriptShowsItsDays(t *testing.T) {
	s := testScript(0.15)
	const first, n, hoursOf = 20, 6, 24 * 30
	type month map[string]*[hoursOf]int
	months := make([]month, n)
	var mu sync.Mutex
	eachCycle(first, n, func(c int) {
		m := month{}
		count := func(what string, at time.Time) {
			if m[what] == nil {
				m[what] = new([hoursOf]int)
			}
			m[what][int(at.Sub(cycleStart(c)).Hours())]++
		}
		st := s.From(t.Context(), cycleStart(c))
		for day := 1; day <= 30; day++ {
			for _, e := range st.Until(cycleStart(c).Add(days(float64(day)))).Events {
				platform, medium := e.AutoProperties["$platform"], e.AutoProperties["$utmMedium"]
				switch {
				case strings.HasPrefix(e.DistinctID, "bot-"):
				case e.Kind == "purchase" && platform == "web":
					count("orders on the website", e.OccurTime)
				case e.Kind == "purchase":
					count("orders in the app", e.OccurTime)
				case e.Kind == "error_occurred" && e.CustomProperties["errorCode"] == "payment_declined":
					count("payments declined", e.OccurTime)
				case e.Kind == "app_crashed":
					count("crashes", e.OccurTime)
				case e.Kind == "page_view":
					count("page views", e.OccurTime)
					if medium == "cpc" || medium == "paid_social" {
						count("page views after an ad", e.OccurTime)
					}
				case e.Kind == "product_viewed":
					count(e.CustomProperties["productName"].(string), e.OccurTime)
				}
			}
		}
		mu.Lock()
		defer mu.Unlock()
		months[c-first] = m
	})

	w := newWorld(t.Context(), s)
	var appOrders int // while cards fail on the website
	for i, m := range months {
		c := first + i
		// in counts what happens from an hour of the cycle until another. usual is what does in the same hours of the other days.
		in := func(what string, from, until int) (sum int) {
			if m[what] == nil {
				return 0
			}
			for _, n := range m[what][max(from, 0):min(until, hoursOf)] {
				sum += n
			}
			return sum
		}
		usual := func(what string, from, until int) float64 {
			var sums []int
			for day := -30; day <= 30; day++ {
				if from, until := from+24*day, until+24*day; day != 0 && from >= 0 && until <= hoursOf {
					sums = append(sums, in(what, from, until))
				}
			}
			slices.Sort(sums)
			return float64(sums[len(sums)/2])
		}
		for _, h := range w.happenings(c) {
			from, until := int(math.Ceil(h.start.Sub(cycleStart(c)).Hours())), int(h.end.Sub(cycleStart(c)).Hours())
			switch h.kind {
			case cardsFail:
				// Whoever came before it began has an hour to pay.
				if n := in("orders on the website", from+1, until); n != 0 {
					t.Errorf("cycle %d: %d orders on the website while cards fail", c, n)
				}
				if n := in("payments declined", from, until); n < 3 {
					t.Errorf("cycle %d: %d payments are declined while cards fail", c, n)
				}
				appOrders += in("orders in the app", from, until)
			case shopDown:
				if n, want := in("page views", from+1, until), usual("page views", from+1, until); float64(n) > want/10 || n == 0 {
					t.Errorf("cycle %d: %d page views while the shop is down, and usually %.0f", c, n, want)
				}
			case adsOff:
				if n, want := in("page views after an ad", from+1, until), usual("page views after an ad", from+1, until); n != 0 || want < 20 {
					t.Errorf("cycle %d: %d page views after an ad while there are none, and usually %.0f", c, n, want)
				}
			case versionOut:
				if h.end.IsZero() {
					continue
				}
				day := from / 24
				worst := max(in("crashes", 24*day, 24*day+24), in("crashes", 24*day+24, 24*day+48))
				if want := usual("crashes", 24*day, 24*day+24); float64(worst) < 4*max(want, 1) {
					t.Errorf("cycle %d: %d crashes on the worst day of a bad version, and usually %.0f", c, worst, want)
				}
			case onSale:
				if n, want := in("page views", from, until), 5*usual("page views", from, from+24); float64(n) < 1.1*want {
					t.Errorf("cycle %d: %d page views in the sale, and usually %.0f", c, n, want)
				}
			case productOut:
				if early, week := in(h.name, 0, from), in(h.name, from, until); early != 0 || week < 40 {
					t.Errorf("cycle %d: %s is looked at %d times before it is out, and %d times in its first week", c, h.name, early, week)
				}
			case siteSends:
			}
		}
	}
	if appOrders == 0 {
		t.Error("nobody orders in the app while cards fail on the website")
	}
}
