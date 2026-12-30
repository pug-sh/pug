package seed

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// Everybody who ever comes to the shop, and each of their visits. All of it follows from the date, the calendar and a person's
// place in their day, so it comes out the same whenever and wherever it is worked out, and nothing has to be remembered.

const (
	newPerDay   = 225.0 // people who come for the first time on a day, at the start of the history
	longestStay = 400 * oneDay
	// followUps is the longest that anything comes of a visit: a cart left in it, then an order for that, then the order sent back.
	followUps = 14 * oneDay
	// readFor is how long after a site begins to send people the last of them comes.
	readFor = 60 * time.Hour
	// pause is the least time between two of somebody's visits. None takes as long.
	pause = 45 * time.Minute

	aiStartsAfter = 40 * oneDay // into the history, so that the first visitor from an AI product is news in it
	aiGrowsFor    = 180 * oneDay
	comeAnyway    = 0.06 // the share of visits that are made while the shop is down, and find it so
)

// Each use of random numbers has a seed of its own, so that one more draw in one leaves the others as they are.
const (
	forLife = 0xD06F00D0 + iota
	forDevice
	forProfile
	forUpdates
	forVisit
	forRobot
	forDay
)

// source is what is random about somebody, or about one of their visits.
func source(use uint64, day, place, visit int) *rand.Rand {
	return rand.New(rand.NewPCG(use, uint64(day)<<44|uint64(place)<<20|uint64(visit)))
}

// pick draws one of items, each as often as its weight says. One without a weight never comes out.
func pick[T any](r *rand.Rand, items []T, weight func(*T) float64) *T {
	var sum float64
	for i := range items {
		sum += weight(&items[i])
	}
	x, last := r.Float64()*sum, 0
	for i := range items {
		w := weight(&items[i])
		if w <= 0 {
			continue
		}
		last = i
		if x -= w; x < 0 {
			break
		}
	}
	return &items[last]
}

func days(n float64) time.Duration { return time.Duration(n * float64(oneDay)) }

// dayOf counts days from 1970, in UTC.
func dayOf(t time.Time) int { return int(t.Unix() / 86400) }

func dayStart(day int) time.Time { return time.Unix(int64(day)*86400, 0).UTC() }

// world is a script with what it takes to look things up quickly. It isn't safe for concurrent use.
type world struct {
	script  *Script
	zones   map[string]*time.Location
	cycles  map[int][]happening
	noises  map[int]float64
	crowds  map[int]*crowd
	shelves map[int]*shelf // by the number of products that have come out
}

func newWorld(s *Script) (*world, error) {
	w := &world{
		script: s, zones: map[string]*time.Location{}, cycles: map[int][]happening{}, noises: map[int]float64{}, crowds: map[int]*crowd{},
		shelves: map[int]*shelf{},
	}
	for _, g := range geoPool {
		if w.zones[g.timezone] != nil {
			continue
		}
		zone, err := time.LoadLocation(g.timezone)
		if err != nil {
			return nil, fmt.Errorf("load the time zone of %s: %w", g.city, err)
		}
		w.zones[g.timezone] = zone
	}
	return w, nil
}

func (w *world) happenings(c int) []happening {
	things, ok := w.cycles[c]
	if !ok {
		things = happeningsIn(c)
		w.cycles[c] = things
	}
	return things
}

// during is what of a kind is going on at t, or nil.
func (w *world) during(t time.Time, kind happeningKind) *happening {
	things := w.happenings(cycleOf(t))
	for i := range things {
		if h := &things[i]; h.kind == kind && !t.Before(h.start) && t.Before(h.end) {
			return h
		}
	}
	return nil
}

// shelf is what the shop sells at t: the catalog, and what has come out since the start of the history.
func (w *world) shelf(t time.Time) *shelf {
	first, n := cycleOf(w.script.Start), 0
	for c := first; c <= cycleOf(t); c++ {
		if slices.ContainsFunc(w.happenings(c), func(h happening) bool { return h.kind == productOut && !h.start.After(t) }) {
			n++
		}
	}
	if w.shelves[n] == nil {
		products := slices.Clone(catalog)
		for i := range n {
			products = append(products, w.script.launched(first+i))
		}
		w.shelves[n] = newShelf(products)
	}
	return w.shelves[n]
}

// growth is how big the shop is at t against the start of the history: 7% more a month for a year. After that it is 1%, so that a
// demo that runs for years doesn't outgrow its server.
func (w *world) growth(t time.Time) float64 {
	since := t.Sub(w.script.Start).Hours() / 24
	return math.Pow(1.0023, min(since, 365)) * math.Pow(1.01, max(since-365, 0)/30)
}

// hourWeights is how busy the hours of a day are by the visitor's own clock: quiet at night, and at its best in the evening.
var hourWeights = [24]float64{
	0.45, 0.35, 0.25, 0.22, 0.22, 0.28, // 00-05
	0.40, 0.55, 0.70, 0.85, 0.95, 1.00, // 06-11
	1.05, 1.00, 0.95, 0.95, 1.00, 1.10, // 12-17
	1.25, 1.40, 1.50, 1.45, 1.20, 0.80, // 18-23
}

var (
	weekShape = [7]float64{1.06, 0.98, 0.95, 0.96, 0.98, 1.00, 1.08} // from Sunday on
	hourShape = func() (out [24]float64) {
		var sum float64
		for _, w := range hourWeights {
			sum += w
		}
		for i, w := range hourWeights {
			out[i] = w * 24 / sum
		}
		return out
	}()
)

const (
	topHour  = 1.85 // more than hourShape ever is
	topNoise = 0.07
	topPull  = 3.6 // more than pull ever is
)

// noise is how much busier a day is than others for no reason at all.
func (w *world) noise(day int) float64 {
	n, ok := w.noises[day]
	if !ok {
		n = 1 + min(max(topNoise/2*source(forDay, day, 0, 0).NormFloat64(), -topNoise), topNoise)
		w.noises[day] = n
	}
	return n
}

// pull is how much t draws people in a time zone, 1 on average.
func (w *world) pull(t time.Time, zone *time.Location) float64 {
	local := t.In(zone)
	f := hourShape[local.Hour()] * weekShape[local.Weekday()] * w.noise(dayOf(t))
	if sale := w.during(t, onSale); sale != nil {
		f *= sale.factor
	}
	if w.during(t, shopDown) != nil {
		f *= comeAnyway
	}
	return f
}

// crowd is how many people come for the first time on one day.
type crowd struct {
	usual   int
	sites   []*happening // the ones that begin to send people on it
	readers []int        // how many each of them sends
}

func (c *crowd) size() int {
	n := c.usual
	for _, r := range c.readers {
		n += r
	}
	return n
}

// siteOf is the site that sends whoever has a place in c, or nil.
func (c *crowd) siteOf(place int) *happening {
	place -= c.usual
	for i, n := range c.readers {
		if place >= 0 && place < n {
			return c.sites[i]
		}
		place -= n
	}
	return nil
}

func (w *world) crowd(day int) *crowd {
	if c, ok := w.crowds[day]; ok {
		return c
	}
	start := dayStart(day)
	size, growth := w.script.Size, w.growth(start)
	busy := weekShape[start.Weekday()] * w.noise(day)
	if sale := w.during(start, onSale); sale != nil {
		busy *= 1 + 1.3*(sale.factor-1)
	}
	c := &crowd{usual: int(math.Round(newPerDay * size * growth * busy))}
	things := w.happenings(cycleOf(start))
	for i := range things {
		if h := &things[i]; h.kind == siteSends && dayOf(h.start) == day {
			c.sites = append(c.sites, h)
			c.readers = append(c.readers, int(h.factor*size*math.Sqrt(growth))) // a bigger shop is talked about more
		}
	}
	w.crowds[day] = c
	return c
}

// person is somebody who comes to the shop.
type person struct {
	day, place int // the day they are of, and their place among those who are
	devices    []*deviceProfile
	geo        *geoEntry
	reads      *happening // the site that sends them, or nil
	first      time.Time  // when they first come
	stays      time.Duration
	r          *rand.Rand // what the rest of their life is drawn from
}

func (p *person) id() string { return fmt.Sprintf("user-%d%04d", p.day, p.place) }

// stay is how long somebody goes on coming at most. It is the first thing drawn of a life, so whoever is long gone costs next to
// nothing.
func stay(r *rand.Rand) time.Duration {
	mean := 30.0
	if r.Float64() < 0.2 {
		mean = 380
	}
	return min(days(r.ExpFloat64()*mean), longestStay)
}

func (w *world) person(day, place int) *person {
	r := source(forLife, day, place, 0)
	p := &person{day: day, place: place, reads: w.crowd(day).siteOf(place), stays: stay(r), r: r}

	device := pick(r, deviceProfiles, func(d *deviceProfile) float64 {
		if p.reads != nil && isApp(d.platform) {
			return 0
		}
		return float64(d.weight)
	})
	p.devices = []*deviceProfile{device}
	p.geo = pick(r, geoPool, func(g *geoEntry) float64 {
		if isApp(device.platform) && (g.country == "IN" || g.country == "BR" || g.country == "ID") {
			return 8 * float64(g.weight) // where the app is big
		}
		return float64(g.weight)
	})
	if r.Float64() < 0.2 {
		second := pick(r, deviceProfiles, func(d *deviceProfile) float64 { return float64(d.weight) })
		if second.platform != device.platform {
			p.devices = append(p.devices, second)
		}
	}

	if p.reads != nil {
		p.first = p.reads.start.Add(min(days(r.ExpFloat64()*7/24), readFor))
		return p
	}
	zone := w.zones[p.geo.timezone]
	for p.first.IsZero() || r.Float64()*topHour >= hourShape[p.first.In(zone).Hour()] {
		p.first = dayStart(day).Add(days(r.Float64()))
	}
	return p
}

// link is what brings somebody to the website.
type link struct {
	weight                                  int
	referrer, source, medium, term, content string
}

// channel is a way to the shop. Of the visitors it brings for the first time, signup is the share who sign up, trials the share of
// those who try the Club at once, and buys the share of the others who order something.
type channel struct {
	links                []link
	first, later         float64 // how much of people's first visits come by it, and of their later ones
	onSale               float64 // how much more of them do during a sale
	ads, ai              bool
	signup, trials, buys float64
}

var channels = []channel{
	{ // typed in, or a bookmark
		links: []link{{weight: 1}}, first: 20, later: 50, onSale: 1, signup: 0.09, trials: 0.12, buys: 0.021,
	},
	{
		links: []link{{weight: 3, referrer: "https://www.google.com"}, {weight: 1, referrer: "https://www.bing.com"}, {weight: 1, referrer: "https://duckduckgo.com"}},
		first: 28, later: 18, onSale: 1, signup: 0.08, trials: 0.12, buys: 0.02,
	},
	{
		links: []link{
			{weight: 1, referrer: "https://www.google.com", source: "google", medium: "cpc", term: "dog treats"},
			{weight: 1, referrer: "https://www.google.com", source: "google", medium: "cpc", term: "puppy harness"},
			{weight: 1, referrer: "https://www.google.com", source: "google", medium: "cpc", term: "dog bed"},
		},
		first: 21, later: 6, onSale: 2.2, ads: true, signup: 0.07, trials: 0.12, buys: 0.018,
	},
	{
		links: []link{
			{weight: 1, referrer: "https://facebook.com", source: "facebook", medium: "paid_social", content: "carousel-1"},
			{weight: 1, referrer: "https://instagram.com", source: "instagram", medium: "paid_social", content: "story-2"},
			{weight: 1, referrer: "https://tiktok.com", source: "tiktok", medium: "paid_social", content: "spark-ad"},
		},
		first: 19, later: 4, onSale: 2.2, ads: true, signup: 0.035, trials: 0.12, buys: 0.007,
	},
	{
		links: []link{
			{weight: 2, referrer: "https://instagram.com"}, {weight: 1, referrer: "https://facebook.com"},
			{weight: 1, referrer: "https://pinterest.com"}, {weight: 1, referrer: "https://www.reddit.com"},
		},
		first: 7, later: 5, onSale: 1, signup: 0.05, trials: 0.12, buys: 0.011,
	},
	{ // the shop's own
		links: []link{{weight: 1, source: "newsletter", medium: "email", content: "weekly-digest"}},
		first: 2, later: 16, onSale: 2.5, signup: 0.14, trials: 0.12, buys: 0.038,
	},
	{
		links: []link{{weight: 1, referrer: "https://www.youtube.com"}},
		first: 0.8, later: 1, onSale: 1, signup: 0.03, trials: 0.12, buys: 0.009,
	},
	{
		links: func() (out []link) {
			for _, a := range aiReferrals {
				out = append(out, link{weight: a.weight, referrer: a.referrer, source: a.utmSource})
			}
			return out
		}(),
		first: 2.6, later: 0.9, onSale: 1, ai: true, signup: 0.11, trials: 0.12, buys: 0.025,
	},
}

// theApp is the way in for whoever has it.
var theApp = channel{signup: 0.40, buys: 0.033}

// reason is why somebody comes.
type reason int

const (
	ofThemselves reason = iota
	newProduct          // the app tells them of one
	cartLeft            // the app reminds them of it
	trialEnds           // an email tells them so
	sendsBack           // something they ordered
)

// due is a visit that somebody will make.
type due struct {
	at      time.Time
	why     reason
	earlier *visit // the one that this one comes of, such as the order that is sent back
}

// visit is one time that somebody comes. What they do on it follows from this alone.
type visit struct {
	at            time.Time
	day, place, n int // whose it is, and which of theirs
	device        *deviceProfile
	version       string // of the app
	justUpdated   bool
	from          *link // nil in the app
	campaign      string
	landing       step // where on the website they come in, or none for the first of steps
	steps         []step
	member        bool   // whether they're in the Club when they come
	known         *visit // the history's first one on which the shop knows them, or nil if it doesn't yet
	earlier       *visit
}

// life works out somebody's visits, one after the other.
type life struct {
	w         *world
	p         *person
	signedUp  bool
	tried     bool // the Club, once in their life
	member    bool // of the Club
	known     *visit
	installed map[*deviceProfile]time.Time
	due       []due // what is still to come, oldest first
	visits    []visit
}

// life is every visit that p ever makes, oldest first. Those before the history's start only decide who p is by then.
func (w *world) life(p *person) []visit {
	l := &life{w: w, p: p, installed: map[*deviceProfile]time.Time{}}
	if w.during(p.first, shopDown) != nil && p.r.Float64() >= comeAnyway {
		return nil
	}
	l.come(due{at: p.first})
	if len(l.visits) == 0 {
		return nil // only an ad would have brought them, and there were none
	}
	l.plan()
	for len(l.due) > 0 {
		next := l.due[0]
		l.due = l.due[1:]
		if next.at.Sub(l.visits[len(l.visits)-1].at) >= pause {
			l.come(next)
		}
	}
	return l.visits
}

// plan works out when l's person comes again, if they do.
func (l *life) plan() {
	w, p, r := l.w, l.p, l.p.r
	comesBack := 0.34
	if l.signedUp {
		comesBack = 0.72
	}
	if p.reads != nil {
		comesBack = p.reads.site.stay
	}
	perDay := min(max(0.13*math.Exp(0.6*r.NormFloat64()), 0.03), 0.9)
	if does(l.visits[0].steps, "wishlist_added") {
		// The one habit that helps, however keen somebody is, for the demo's ideas to find.
		comesBack, perDay = min(1.7*comesBack, 1), 1.35*perDay
	}
	if r.Float64() >= comesBack {
		return
	}
	until, zone := p.first.Add(p.stays), w.zones[p.geo.timezone]
	for at := p.first; ; {
		at = at.Add(days(r.ExpFloat64() / (perDay * topPull)))
		if at.After(until) {
			break
		}
		if r.Float64()*topPull < w.pull(at, zone) {
			l.expect(due{at: at})
		}
	}
	if slices.ContainsFunc(p.devices, func(d *deviceProfile) bool { return isApp(d.platform) }) {
		for c := cycleOf(p.first); c <= cycleOf(until); c++ {
			for _, h := range w.happenings(c) {
				if h.kind != productOut {
					continue
				}
				at := h.start.Add(15*time.Hour + min(days(r.ExpFloat64()/12), 8*time.Hour))
				if at.Before(until) && r.Float64() < 0.13 {
					l.expect(due{at: at, why: newProduct})
				}
			}
		}
	}
}

// expect puts d in its place among the visits to come.
func (l *life) expect(d due) {
	i, _ := slices.BinarySearchFunc(l.due, d.at, func(e due, at time.Time) int { return e.at.Compare(at) })
	l.due = slices.Insert(l.due, i, d)
}

// come adds a visit, unless nothing brings l's person after all.
func (l *life) come(d due) {
	w, p, r := l.w, l.p, l.p.r
	v := visit{at: d.at.Truncate(time.Millisecond), day: p.day, place: p.place, n: len(l.visits), member: l.member, earlier: d.earlier}
	v.device = l.device(d)
	if v.device == nil || d.why == newProduct && !l.signedUp {
		return
	}
	app, down := isApp(v.device.platform), w.during(v.at, shopDown) != nil
	way := &theApp
	if !app {
		way, v.from, v.campaign = l.way(&v, d.why)
		if way.ads && w.during(v.at, adsOff) != nil {
			return
		}
	}

	var install, crashes bool
	if app {
		install = l.installed[v.device].IsZero()
		if install {
			l.installed[v.device] = v.at
		}
		version := w.versionOf(p, l.installed[v.device], v.at)
		v.version, v.justUpdated = version.name, v.at.Sub(version.start) < 3*oneDay
		switch {
		case install:
		case v.at.Before(version.end):
			crashes = r.Float64() < 0.35
		case v.at.Sub(version.start) < 2*oneDay:
			crashes = r.Float64() < 0.07
		}
	}
	switch {
	case down && app:
		v.steps = appDownSteps
	case down:
		v.steps = webDownSteps
	case crashes:
		v.steps = appCrashSteps
	default:
		v.steps = l.steps(&v, d.why, way, install)
	}
	if !app && !down && v.steps[0] == (step{"page_view", "home"}) {
		v.landing = l.landing(&v)
	}
	if install {
		v.steps = append([]step{{"app_install", ""}}, v.steps...)
	}

	l.signedUp, l.tried = l.signedUp || does(v.steps, "signup"), l.tried || does(v.steps, "trial_started")
	l.member = l.member || does(v.steps, "subscription_started")
	if l.known == nil && l.signedUp && !v.at.Before(w.script.Start) {
		l.known = &v
	}
	v.known = l.known
	l.visits = append(l.visits, v)

	switch {
	case does(v.steps, "trial_started") && r.Float64() < 0.45:
		l.expect(due{at: v.at.Add(7*oneDay + days(r.Float64()/4)), why: trialEnds, earlier: &v})
	case does(v.steps, "purchase"):
		if l.signedUp && r.Float64() < 0.04 {
			l.expect(due{at: v.at.Add(days(3 + 9*r.Float64())), why: sendsBack, earlier: &v})
		}
	case app && l.signedUp && does(v.steps, "add_to_cart") && r.Float64() < 0.12:
		l.expect(due{at: v.at.Add(days((20 + 8*r.Float64()) / 24)), why: cartLeft, earlier: &v})
	}
}

// does reports whether steps have one of a kind.
func does(steps []step, kind string) bool {
	return slices.ContainsFunc(steps, func(s step) bool { return s.kind == kind })
}

// device is what l's person uses on a visit, or nil when the app would have to reach them and they don't have it.
func (l *life) device(d due) *deviceProfile {
	devices := l.p.devices
	switch d.why {
	case newProduct:
		for _, own := range devices {
			if !l.installed[own].IsZero() {
				return own
			}
		}
		return nil
	case cartLeft:
		return d.earlier.device
	case trialEnds, sendsBack:
		for _, own := range devices {
			if !isApp(own.platform) {
				return own
			}
		}
		// Whoever has only the app opens the browser on the same phone.
		return &deviceProfiles[slices.IndexFunc(deviceProfiles, func(o deviceProfile) bool { return !isApp(o.platform) && o.os == devices[0].os })]
	case ofThemselves:
	}
	if len(l.visits) == 0 {
		return devices[0]
	}
	return devices[l.p.r.IntN(len(devices))]
}

var (
	// The ways of those who come to the website for a reason.
	trialEndsMail = channel{links: []link{{source: "newsletter", medium: "email", content: "trial-ends"}}}
	typedIn       = channel{links: []link{{}}}

	ownCampaigns = []string{"new-arrivals", "retargeting", "brand"}
	adCountries  = map[string]bool{"US": true, "GB": true, "CA": true, "AU": true}
)

// way is how a visit to the website comes about.
func (l *life) way(v *visit, why reason) (way *channel, from *link, campaign string) {
	w, p, r := l.w, l.p, l.p.r
	switch {
	case why == trialEnds:
		return &trialEndsMail, &trialEndsMail.links[0], "pug-club"
	case why == sendsBack:
		return &typedIn, &typedIn.links[0], ""
	case v.n == 0 && p.reads != nil:
		way = &p.reads.site.channel
		if from = &way.links[0]; from.medium != "" {
			campaign = fmt.Sprintf("issue-%d", 100+cycleOf(v.at))
		}
		return way, from, campaign
	}
	sale := w.during(v.at, onSale)
	way = pick(r, channels, func(c *channel) float64 {
		f := c.later
		if v.n == 0 {
			f = c.first
		}
		if sale != nil {
			f *= c.onSale
		}
		start := w.script.Start
		switch {
		case c.ads && !adCountries[p.geo.country], c.ai && v.at.Before(start.Add(aiStartsAfter)):
			return 0
		case c.ai:
			f *= aiGrowth(v.at, start.Add(aiGrowsFor))
		}
		return f
	})
	from = pick(r, way.links, func(l *link) float64 { return float64(l.weight) })
	if from.medium != "" {
		campaign = ownCampaigns[r.IntN(len(ownCampaigns))]
		if sale != nil && r.Float64() < 0.75 {
			campaign = slugOf(sale.name)
		}
	}
	return way, from, campaign
}

func (l *life) landing(v *visit) step {
	if v.n == 0 && l.p.reads != nil {
		return l.p.reads.site.landing
	}
	return landingStep(l.p.r, v.from.medium, v.from.referrer)
}

// What people run into when something is broken, and a sign-up that goes on to a trial.
var (
	webDownSteps  = []step{{"page_view", "home"}, {"error_occurred", "500"}}
	appDownSteps  = []step{{"app_open", ""}, {"error_occurred", "network"}}
	appCrashSteps = journeyByName(appJourneys, "app-crash").steps

	signupTrialSteps = []step{
		{"page_view", "home"}, {"page_view", "club"}, {"scroll", ""}, {"page_view", "signup"}, {"form_start", "signup"},
		{"form_submit", "signup"}, {"signup", ""}, {"trial_started", ""},
	}
)

// steps decides what l's person does while the shop is up. isNew says that they have just installed the app.
func (l *life) steps(v *visit, why reason, way *channel, isNew bool) []step {
	w, r, app := l.w, l.p.r, v.from == nil
	cardsFailed := w.during(v.at, cardsFail) != nil
	switch why {
	case newProduct:
		return []step{
			{"notification_received", "new-arrivals"}, {"notification_clicked", "new-arrivals"}, {"app_open", ""},
			{"screen_view", "Product Detail"}, {"product_viewed", w.newest(v.at)}, {"app_close", ""},
		}
	case cartLeft:
		return journeyByName(appJourneys, "push-recovery").steps
	case trialEnds:
		return paid(journeyByName(webJourneys, "club-convert").steps, cardsFailed)
	case sendsBack:
		return journeyByName(webJourneys, "refund").steps
	case ofThemselves:
	}

	signup, buys := way.signup, way.buys
	if v.n > 0 {
		signup, buys = 0.6*signup, buys/0.6
		if app {
			signup = 0.10 // it asks when it's new
		}
	}
	if x := r.Float64(); !l.signedUp && x < signup {
		switch {
		case app:
			return appInstallJourney.steps[1:]
		case x < signup*way.trials:
			return signupTrialSteps
		default:
			return webSignupJourney.steps
		}
	}
	if isNew {
		return journeyByName(appJourneys, "app-browse").steps
	}
	if sale := w.during(v.at, onSale); sale != nil {
		buys *= 2.3 / sale.factor // a sale that draws more people doesn't bring more money than the others
	}
	if l.member {
		buys *= 2
	}
	if r.Float64() < buys {
		if app {
			return journeyByName(appJourneys, "app-purchase").steps
		}
		name := "purchase"
		if r.IntN(3) == 0 {
			name = "purchase-multi-coupon"
		}
		return paid(journeyByName(webJourneys, name).steps, cardsFailed)
	}
	if !app && l.signedUp && !l.tried && r.Float64() < 0.012 {
		return journeyByName(webJourneys, "club-trial").steps
	}
	if h := w.during(v.at, productOut); h != nil {
		// It's on the front page and on the app's first screen.
		looks := 0.09
		if app {
			looks = 0.16
		}
		if v.at.Sub(h.start) < oneDay {
			looks *= 1.8
		}
		if r.Float64() < looks {
			if app {
				return []step{{"app_open", ""}, {"screen_view", "Home"}, {"screen_view", "Product Detail"}, {"product_viewed", w.newest(v.at)}, {"app_close", ""}}
			}
			return []step{{"page_view", "home"}, {"product_viewed", w.newest(v.at)}, {"scroll", ""}}
		}
	}
	mix := webMix
	if app {
		mix = appMix
	}
	return pick(r, mix, func(j *journeyDef) float64 {
		if j.memberOnly && !l.signedUp {
			return 0
		}
		return float64(j.weight)
	}).steps
}

// What people do now and then: every journey but those that they come to by the rules above.
var (
	webMix = without(webJourneys, "purchase", "purchase-multi-coupon", "club-trial", "club-convert", "refund")
	appMix = without(appJourneys, "app-purchase", "push-recovery")
)

func without(journeys []journeyDef, names ...string) []journeyDef {
	return slices.DeleteFunc(slices.Clone(journeys), func(j journeyDef) bool { return slices.Contains(names, j.name) })
}

// newest is the slug of the product that came out last.
func (w *world) newest(t time.Time) string {
	products := w.shelf(t).products
	return products[len(products)-1].slug
}

// paid is steps, or what becomes of them while cards fail: two tries where the shop would take the money.
func paid(steps []step, cardsFailed bool) []step {
	if !cardsFailed {
		return steps
	}
	i := slices.IndexFunc(steps, func(s step) bool {
		return s == step{"checkout_step_completed", "payment"} || s.kind == "trial_converted"
	})
	return append(slices.Clone(steps[:i]), step{"error_occurred", "payment_declined"}, step{"error_occurred", "payment_declined"})
}

// versionOf is the version of the app that p has at t. A new one is there at once for whoever installs it, and the others take
// their own time to update.
func (w *world) versionOf(p *person, installed, t time.Time) happening {
	for c := cycleOf(t); ; c-- {
		things := w.happenings(c)
		for i := range slices.Backward(things) {
			h := things[i]
			if h.kind != versionOut || h.start.After(t) {
				continue
			}
			r := source(forUpdates, p.day, p.place, dayOf(h.start))
			wait := 2.6 * r.ExpFloat64()
			if r.Float64() < 0.08 {
				wait *= 12
			}
			if !h.start.After(installed) || t.Sub(h.start) >= days(wait) {
				return h
			}
		}
	}
}

// visitsIn is what everybody does from a time until another, oldest first.
func (w *world) visitsIn(from, until time.Time) []visit {
	var out []visit
	for day := dayOf(from.Add(-longestStay - readFor - followUps)); day <= dayOf(until); day++ {
		for place := range w.crowd(day).size() {
			if dayStart(day + 1).Add(readFor + stay(source(forLife, day, place, 0)) + followUps).Before(from) {
				continue
			}
			for _, v := range w.life(w.person(day, place)) {
				if !v.at.Before(from) && v.at.Before(until) {
					out = append(out, v)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b visit) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.day, b.day), cmp.Compare(a.place, b.place), cmp.Compare(a.n, b.n))
	})
	return out
}
