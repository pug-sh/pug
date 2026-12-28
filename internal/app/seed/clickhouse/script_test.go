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

// eventsSize is of the story that shopEvents tells: a shop of a tenth of the demo's size.
const eventsSize = 0.1

var eventsOnce = sync.OnceValues(func() (Part, error) {
	s := testScript(eventsSize)
	st, err := s.From(s.Start)
	if err != nil {
		return Part{}, err
	}
	return st.Until(cycleStart(21)), nil
})

// shopEvents is what happens in the script's first three cycles, which have a bad day of each kind. Playing them takes seconds with
// -race and coverage, so the tests share them, and none may change anything about them.
func shopEvents(t *testing.T) Part {
	t.Helper()
	part, err := eventsOnce()
	if err != nil {
		t.Fatal(err)
	}
	return part
}

// TestStreamInPieces plays 34 days at once, in pieces, and a day of them from the middle on. All of them are to say the same, since a
// restart of the worker goes on from the time of the newest event, and the live demo asks every few seconds. The shop is tiny, since
// each stream looks back a year for those who still come.
func TestStreamInPieces(t *testing.T) {
	s := testScript(0.03)
	end := s.Start.Add(34 * oneDay)
	whole := testStream(t, s, s.Start).Until(end)
	same := func(name string, from, until time.Time, pieces []Part) {
		t.Helper()
		var want []LiveEvent
		for _, e := range whole.Events {
			if !e.OccurTime.Before(from) && e.OccurTime.Before(until) {
				want = append(want, e)
			}
		}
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
			if !p.UpdateTime.Before(from) && p.UpdateTime.Before(until) {
				wantProfiles[p.ID] = p
			}
		}
		if diff := cmp.Diff(wantProfiles, profiles); diff != "" {
			t.Errorf("%s: other profiles: %.2000s", name, diff)
		}
	}

	r := rand.New(rand.NewPCG(1, 2))
	st := testStream(t, s, s.Start)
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
	same(fmt.Sprintf("in %d pieces", len(pieces)), s.Start, end, pieces)

	at := func(kind string) time.Time { // in the second half
		half := whole.Events[len(whole.Events)/2:]
		i := slices.IndexFunc(half, func(e LiveEvent) bool { return e.Kind == kind })
		if i < 0 {
			t.Fatalf("no %s in the second half", kind)
		}
		return half[i].OccurTime
	}
	for name, from := range map[string]time.Time{
		"the first visits":           s.Start.Add(20 * time.Minute),
		"a sign-up":                  at("signup"),
		"the minute after a sign-up": at("signup").Add(time.Minute),
		"somebody joining the Club":  at("subscription_started"),
		"the end of a cycle":         s.Start.Add(30*oneDay - 10*time.Minute),
	} {
		until := from.Add(oneDay)
		same("from "+name+" on", from, until, []Part{testStream(t, s, from).Until(until)})
	}
}

// TestProfilesFollowEvents cuts the story right before everybody's sign-up, and before they join the Club. Until then the shop doesn't
// know it, however long they have been there, and from then on it does.
func TestProfilesFollowEvents(t *testing.T) {
	s := testScript(eventsSize)
	end := s.Start.Add(30 * oneDay)
	first, signedUp, joined := map[string]time.Time{}, map[string]time.Time{}, map[string]time.Time{}
	var cuts []time.Time
	for _, e := range shopEvents(t).Events {
		if !e.OccurTime.Before(end) {
			break
		}
		if _, ok := first[e.DistinctID]; !ok {
			first[e.DistinctID] = e.OccurTime
		}
		switch e.Kind {
		case "signup":
			signedUp[e.DistinctID] = e.OccurTime
		case "subscription_started":
			joined[e.DistinctID] = e.OccurTime
		default:
			continue
		}
		cuts = append(cuts, e.OccurTime)
	}

	states := map[string][]LiveProfile{}
	st, from := testStream(t, s, s.Start), s.Start
	for _, until := range append(cuts, end) {
		for _, p := range st.Until(until).Profiles {
			if p.UpdateTime.Before(from) || !p.UpdateTime.Before(until) {
				t.Fatalf("from %s until %s the profile of %s changes at %s", from, until, p.ID, p.UpdateTime)
			}
			states[p.ID] = append(states[p.ID], p)
		}
		from = until
	}

	var atOnce int // the shop gets to know them on the visit on which they join
	for id := range first {
		known, isNew := signedUp[id]
		joins, member := joined[id]
		got := states[id]
		if !isNew {
			known = first[id] // they had signed up before the history began, or never do
			if member && joins.Sub(known) < pause {
				atOnce++
			}
		}
		if len(got) == 0 && !isNew && !member {
			continue
		}
		want := []time.Time{known}
		if member {
			want = append(want, joins)
		}
		if len(got) != len(want) {
			t.Fatalf("the profile of %s has %d states, want %d", id, len(got), len(want))
		}
		for i, p := range got {
			if !p.CreateTime.Equal(known) || !p.UpdateTime.Equal(want[i]) {
				t.Errorf("state %d of %s is of %s, and they are known since %s, want %s and %s", i, id, p.UpdateTime, p.CreateTime, want[i], known)
			}
			if in := p.Properties["pug_club"] == true; member && in != (i == 1) || isNew && !member && in {
				t.Errorf("state %d of %s says pug_club = %v, and they join at %s", i, id, in, joins)
			}
		}
	}
	if len(signedUp) < 100 || len(joined) < 5 || atOnce == 0 {
		t.Errorf("only %d people sign up and %d join, %d of these on the history's first visit of theirs", len(signedUp), len(joined), atOnce)
	}
}

// TestFromWithoutAZone takes the rules of a time zone away. With UTC in their place everybody there would come at other times, and the
// story would be another one.
func TestFromWithoutAZone(t *testing.T) {
	all := geoPool
	t.Cleanup(func() { geoPool = all })
	geoPool = append(slices.Clone(all), geoEntry{city: "Atlantis", timezone: "Atlantic/Atlantis", weight: 1})
	if _, err := testScript(0.01).From(cycleStart(18)); err == nil || !strings.Contains(err.Error(), "Atlantic/Atlantis") {
		t.Errorf("without the rules of a zone From returns %v, want an error that names it", err)
	}
}

// TestScriptEvents checks what the tables and the worker count on in every event: an id that nobody else's has, be it another project's
// or the old generator's, a time that the table keeps, and that a visit ends.
func TestScriptEvents(t *testing.T) {
	s := testScript(0.03)
	from := s.Start.Add(100 * oneDay)
	part := testStream(t, s, from).Until(from.Add(5 * oneDay))
	other := *s
	other.ProjectID = "other"
	others, theirs := map[string]bool{}, 0
	for _, e := range testStream(t, &other, from).Until(from.Add(5 * oneDay)).Events {
		others[e.EventID] = true
		if e.Kind != "crawler_request" {
			theirs++
		}
	}
	for day := range 5 {
		start := from.AddDate(0, 0, day)
		for _, e := range crawlerDay(s.ProjectID, start, start.Add(oneDay), from) {
			others[e.eventID] = true
		}
	}

	ids, starts, people := map[string]bool{}, map[string]time.Time{}, map[string]string{}
	last := from
	for _, e := range part.Events {
		if id, err := uuid.Parse(e.EventID); err != nil || id.Version() != 5 || ids[e.EventID] || others[e.EventID] {
			t.Fatalf("event id %q is no UUID of version 5, or is there twice, or is somebody else's", e.EventID)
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
	if share := float64(robots) / float64(len(part.Events)); robots == 0 || share > 0.03 || crawlers < 100 {
		t.Errorf("%d events of robots and %d crawler requests among %d", robots, crawlers, len(part.Events))
	}
	if n := len(part.Events) - crawlers; theirs != n {
		t.Errorf("another project's visitors have %d events, want the same %d", theirs, n)
	}
}

// TestSessionShowsItsVisit finds in the events what was decided for their visit: who comes, by what way, where they land, and with
// which version of the app.
func TestSessionShowsItsVisit(t *testing.T) {
	w, people := shopPeople(t)
	names, landed, members := map[string]any{}, 0, 0
	var starts, opened [2]float64 // how long the app takes to open on Android, in all, and how often: usually, and after an update
	for i, p := range people {
		if i%15 != 0 { // so many are enough
			continue
		}
		for _, v := range p.visits {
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
			for _, profile := range w.profiles(&v, events) {
				name := profile.Properties["name"]
				if before, ok := names[p.id()]; ok && before != name {
					t.Fatalf("%s was %v, and is %v now", p.id(), before, name)
				}
				names[p.id()] = name
			}
		}
	}
	if landed < 50 || members == 0 {
		t.Errorf("only %d visits begin on a certain page, and %d orders are by members of the Club", landed, members)
	}
	if usual, after := starts[0]/opened[0], starts[1]/opened[1]; opened[0] == 0 || opened[1] == 0 || after < 1.2*usual {
		t.Errorf("the app takes %.0f ms to open after an update (%.0f times), and usually %.0f (%.0f times)", after, opened[1], usual, opened[0])
	}
}

// TestScriptCrawlers holds the crawlers to the shop's size, and lets those that fetch pages for an answer come more often for half a
// year.
func TestScriptCrawlers(t *testing.T) {
	week := func(size float64, after int) (answers, others float64) {
		st := &Stream{w: testWorld(t, testScript(size))}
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
	answers, others := week(0.4, 0)
	for _, tt := range []struct {
		name                string
		size                float64
		after               int
		wantMore, wantOther float64
	}{{"half the size", 0.2, 0, 0.5, 0.5}, {"half a year later", 0.4, 26 * 7, 1.58, 1}, {"a year later", 0.4, 52 * 7, 1.58, 1}} {
		a, o := week(tt.size, tt.after)
		if math.Abs(a/answers-tt.wantMore) > 0.15*tt.wantMore || math.Abs(o/others-tt.wantOther) > 0.15*tt.wantOther {
			t.Errorf("%s: %.2f times the requests for answers and %.2f times the others, want %.2f and %.2f", tt.name, a/answers, o/others, tt.wantMore, tt.wantOther)
		}
	}
}

// TestStoredPeople reads the events back by person, as the app shows them: the same phone in the same place on every visit, a refund of
// the order they placed, and a profile for whoever signed up and nobody else.
func TestStoredPeople(t *testing.T) {
	part := shopEvents(t)
	type somebody struct {
		places, phones   map[string]bool
		signedUp, joined time.Time
		member           bool               // by an order of theirs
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
			p.member = p.member || c["membership"] == "Member"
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
		} else if who.member && !member {
			t.Errorf("%s orders as a member of the Club, and their profile says they aren't one", p.ID)
		} else if member && who.joined.IsZero() {
			counts["members from before the first day"]++
		}
		if !who.signedUp.IsZero() && !p.CreateTime.Equal(who.signedUp) {
			t.Errorf("%s signed up at %s and is known since %s", p.ID, who.signedUp, p.CreateTime)
		}
	}
	if counts["members from before the first day"] == 0 {
		t.Error("nobody was in the Club before the first day")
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

// TestScriptShowsItsDays reads three cycles of events by the hour, with each kind of day at least once, and looks for what the
// calendar says happened.
func TestScriptShowsItsDays(t *testing.T) {
	const first, hoursOf = 18, 24 * 30
	var months [3]map[string]*[hoursOf]int
	for _, e := range shopEvents(t).Events {
		if strings.HasPrefix(e.DistinctID, "bot-") {
			continue
		}
		c := cycleOf(e.OccurTime)
		count := func(what string) {
			m := months[c-first]
			if m == nil {
				m = map[string]*[hoursOf]int{}
				months[c-first] = m
			}
			if m[what] == nil {
				m[what] = new([hoursOf]int)
			}
			m[what][int(e.OccurTime.Sub(cycleStart(c)).Hours())]++
		}
		switch medium, version := e.AutoProperties["$utmMedium"], fmt.Sprint(e.AutoProperties["$appVersion"]); e.Kind {
		case "purchase":
			if e.AutoProperties["$platform"] == "web" {
				count("orders on the website")
			}
		case "error_occurred":
			if e.CustomProperties["errorCode"] == "payment_declined" {
				count("payments declined")
			}
		case "app_open":
			count("visits with " + version)
		case "app_crashed":
			count("crashes of " + version)
		case "page_view":
			count("page views")
			if medium == "cpc" || medium == "paid_social" {
				count("page views after an ad")
			}
		case "product_viewed":
			count(e.CustomProperties["productName"].(string))
		}
	}

	w := testWorld(t, testScript(eventsSize))
	var inSales, usually float64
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
			case shopDown:
				if n, want := in("page views", from+1, until), usual("page views", from+1, until); float64(n) > want/5 || n == 0 {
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
				if n, all := in("crashes of "+h.name, from, until), in("visits with "+h.name, from, until); n < 3 || 10*n < all {
					t.Errorf("cycle %d: %s crashes in %d of %d visits until the next update", c, h.name, n, all)
				}
			case onSale:
				inSales += float64(in("page views", from, until))
				usually += 5 * usual("page views", from, from+24)
			case productOut: // on the front page: the other products are looked at 70 times a week at most
				if early, week := in(h.name, 0, from), in(h.name, from, until); early != 0 || week < 100 {
					t.Errorf("cycle %d: %s is looked at %d times before it is out, and %d times in its first week", c, h.name, early, week)
				}
			case siteSends:
			}
		}
	}
	if inSales < 1.2*usually {
		t.Errorf("%.0f page views in the sales, and usually %.0f", inSales, usually)
	}
}
