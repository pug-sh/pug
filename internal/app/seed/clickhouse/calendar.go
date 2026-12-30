package seed

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
)

// The shop's calendar follows from the date alone, so the demo's past, the live demo and a restart agree on it. Every cycle has a
// sale, a new product, an app update and a website or two that send visitors, and now and then something goes wrong.

type happeningKind int

const (
	onSale happeningKind = iota
	siteSends
	productOut
	versionOut
	cardsFail // card payments on the website
	shopDown
	adsOff
)

// happening is one thing in the calendar. It lies within its cycle.
type happening struct {
	kind       happeningKind
	start, end time.Time // end is exclusive, and zero for a version that needs no fix
	factor     float64   // how much busier a sale is than other days, or how many people a site sends
	site       *site
	name       string // of a sale, a version or a new product
}

// site is a website that sends many people at once.
type site struct {
	channel
	people  float64
	stay    float64 // the share of them who come back
	landing step
}

var sites = []site{
	{ // a dog blog
		links: []link{{referrer: "https://thedailywag.example/"}}, signup: 0.11, trials: 0.18, buys: 0.05,
		people: 380, stay: 0.45, landing: step{"help_article_viewed", "food-transition-guide"},
	},
	{
		links: []link{{referrer: "https://www.youtube.com/"}}, signup: 0.02, trials: 0.13, buys: 0.006,
		people: 750, stay: 0.12, landing: step{"product_viewed", "treat-puzzle-board"},
	},
	{ // a newsletter
		links:  []link{{referrer: "https://puppypost.example/", source: "puppypost", medium: "newsletter"}},
		signup: 0.18, trials: 0.25, buys: 0.11,
		people: 240, stay: 0.60, landing: step{"product_list_viewed", ""},
	},
	{
		links: []link{{referrer: "https://www.reddit.com/"}}, signup: 0.04, trials: 0.125, buys: 0.0125,
		people: 520, stay: 0.25, landing: step{"product_viewed", "emotional-support-tennis-ball"},
	},
}

const (
	// cycleLen is how long it takes until the same kinds of days come again. The boards show 30 days, so they always hold one sale.
	cycleLen     = 30 * oneDay
	calendarSeed = 0xCA1E4DA8
)

// cycleEpoch is when cycle 0 began.
var cycleEpoch = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

func cycleStart(c int) time.Time { return cycleEpoch.Add(time.Duration(c) * cycleLen) }

func cycleOf(t time.Time) int { return rounds(int(t.Sub(cycleEpoch)), int(cycleLen)) }

// mod is a's place in its round of n, for an a below 0 too.
func mod(a, n int) int { return (a%n + n) % n }

// rounds is how many rounds of n are over at a.
func rounds(a, n int) int { return (a - mod(a, n)) / n }

// HistoryStart is where the history of a demo begins that shows the shop's last so many months. It is the start of the cycle that was
// on then, so it is midnight, and never the middle of a sale.
func HistoryStart(now time.Time, months int) time.Time {
	return cycleStart(cycleOf(now.AddDate(0, -months, 0)))
}

// IsCycleStart reports whether t can be the start of a demo's history.
func IsCycleStart(t time.Time) bool { return t.Equal(cycleStart(cycleOf(t))) }

// happeningsIn is what happens in cycle c, oldest first. A sale takes days 10 to 14. Everything else has a slot of its own, in another
// order each time. The draws and their order decide the demo's past, so a change of either moves days that are stored already.
func happeningsIn(c int) []happening {
	r := rand.New(rand.NewPCG(calendarSeed, uint64(c)))
	at := func(day, hour int) time.Time {
		return cycleStart(c).Add(time.Duration(day)*oneDay + time.Duration(hour)*time.Hour)
	}
	early, late, last := []int{2 + r.IntN(2), 6 + r.IntN(2)}, []int{18 + r.IntN(2), 22 + r.IntN(2)}, 26+r.IntN(2)
	e, l := r.IntN(2), r.IntN(2)
	update, launch := early[e], late[l] // each about four weeks after the one before
	others := []int{early[1-e], late[1-l], last}
	r.Shuffle(len(others), func(i, j int) { others[i], others[j] = others[j], others[i] })
	first, second, third := others[0], others[1], others[2]

	out := []happening{{
		kind: onSale, start: at(10, 0), end: at(15, 0), name: saleIn(at(14, 0)),
		factor: []float64{1.2, 1.28, 1.62}[mod(c, 3)] + 0.06*r.Float64(),
	}}
	sends := func(day int, s *site, size float64) {
		from := at(day, 8+r.IntN(7))
		out = append(out, happening{kind: siteSends, start: from, end: at(day+3, 0), site: s, factor: s.people * size * (0.85 + 0.3*r.Float64())})
	}

	i := mod(c, len(sites))
	sends(first, &sites[i], 1)
	if c%2 == 0 {
		sends(second, &sites[(i+1+mod(c, 3))%len(sites)], 0.65)
	} else {
		from := at(second, 7+r.IntN(5))
		out = append(out, happening{kind: adsOff, start: from, end: from.Add(2 * oneDay)})
	}
	out = append(out, happening{kind: productOut, start: at(launch, 0), end: at(launch+7, 0), name: newProducts[mod(c, len(newProducts))].name})

	version := happening{kind: versionOut, start: at(update, 10), name: fmt.Sprintf("%d.%d.0", 2+rounds(c, 13), mod(c, 13))}
	switch mod(c, 3) {
	case 0:
		from := at(third, 6+r.IntN(4))
		out = append(out, happening{kind: cardsFail, start: from, end: from.Add(time.Duration(20+r.IntN(5)) * time.Hour)})
	case 1:
		version.end = at(update+2, 9+r.IntN(5))
		out = append(out, happening{kind: versionOut, start: version.end, name: fix(version.name)})
		if c%2 != 0 { // the other cycles have two sites already
			sends(third, &sites[(i+2)%len(sites)], 0.65)
		}
	case 2:
		from := at(third, 16+r.IntN(2))
		out = append(out, happening{kind: shopDown, start: from, end: from.Add(time.Duration(5+r.IntN(2))*time.Hour + 30*time.Minute)})
	}
	out = append(out, version)
	slices.SortFunc(out, func(a, b happening) int { return a.start.Compare(b.start) })
	return out
}

// fix is the version that mends a broken one.
func fix(version string) string { return version[:len(version)-1] + "1" }

// monthlySales are the names of each month's sale. Its campaign is the name's slug.
var monthlySales = [12]string{
	"New Year sale", "Cozy dogs sale", "Spring sale", "Treat week", "Walkies sale", "Summer sale", "Beach dogs sale", "Dog days sale",
	"Back in stock sale", "Howl-oween sale", "Sweater weather sale", "Holiday sale",
}

// saleIn is the name of the sale whose last day is given. One that ends on the 31st is the second in its month.
func saleIn(lastDay time.Time) string {
	if lastDay.Day() == 31 {
		return "Extra days sale"
	}
	return monthlySales[lastDay.Month()-1]
}

// newProducts come out in turn, one a cycle.
var newProducts = []struct {
	name, category, brand string
	price                 float64
}{
	{"Glow-in-the-Dark Flying Disc", "toys", "Fetch & Co", 18},
	{"Heated Snuggle Blanket", "home", "Cozy Hound", 54},
	{"Blueberry Yogurt Drops", "treats", "The Barkery", 11},
	{"Rainproof Booties", "gear", "Tailwind", 33},
	{"Snuffle Carpet", "toys", "Fetch & Co", 29},
	{"Self-Filling Water Bowl", "home", "Cozy Hound", 47},
	{"Pumpkin Tummy Biscuits", "treats", "The Barkery", 13},
	{"Hands-Free Running Leash", "gear", "Tailwind", 31},
	{"Squeaky Croissant", "toys", "Fetch & Co", 12},
	{"Cooling Summer Mat", "home", "Cozy Hound", 39},
	{"Turkey Meatball Mix", "food", "Wagwell", 44},
	{"Backpack for Small Dogs", "gear", "Tailwind", 41},
	{"Lick Mat Deluxe", "toys", "Fetch & Co", 15},
	{"Bathrobe for Wet Dogs", "grooming", "Snout & About", 36},
	{"Salmon Skin Twists", "treats", "The Barkery", 14},
	{"Camping Cot for Dogs", "home", "Cozy Hound", 72},
	{"Mint Tooth Gel", "grooming", "Snout & About", 12},
	{"Remote Ball Roller", "toys", "Fetch & Co", 49},
	{"Birthday Bandana Set", "gear", "Tailwind", 16},
	{"Window Perch", "home", "Cozy Hound", 58},
	{"Duck Feather Tug", "toys", "Fetch & Co", 13},
	{"Snore-Proof Pillow", "home", "Cozy Hound", 27},
	{"Harness Light Clip", "gear", "Tailwind", 14},
	{"Antler Chew Duo", "treats", "The Barkery", 26},
	{"Travel Crate Light", "gear", "Tailwind", 84},
	{"Cardboard Castle", "toys", "Fetch & Co", 34},
}

// launched is the product that comes out in cycle c of s. When all names have had their turn, they start again with a number.
func (s *Script) launched(c int) product {
	turn, again := mod(c, len(newProducts)), (c-cycleOf(s.Start))/len(newProducts)
	n := newProducts[turn]
	name := n.name
	if again > 0 {
		name = fmt.Sprintf("%s %d", n.name, again+1)
	}
	return newCatalogProduct(len(catalogSeed)+again*len(newProducts)+turn, name, n.category, n.brand, n.price)
}

// Why something went wrong, in turn. Each kind has as many reasons as it takes for none to come back within the three months that
// the app's Notes page opens on.
var (
	cardsFailed = []string{
		"Card payments on the website failed for %d hours. A key had expired.",
		"Nobody could pay by card on the website for %d hours. We had changed the checkout's settings.",
		"Card payments on the website failed for %d hours, until our payment provider had undone an update.",
	}
	shopWasDown = []string{
		"The shop was down all evening, after a server move.",
		"The shop was down for about six hours. The database had run out of space.",
		"Nobody could open the shop all evening. Its certificate had expired.",
	}
	adsWereOff = []string{
		"No ads for two days. The card that pays for them had expired.",
		"The ads stopped for two days, until we had reworded one of them.",
		"Two days without ads. The month's budget was used up, so we raised it.",
	}
)

// Note is what a team running the shop would note on its charts.
type Note struct {
	Start, End time.Time // End is exclusive
	Text       string
	Emoji      string
	Category   commonannotationsv1.Category
}

// Notes returns what Biscuit, the shop's owner, writes in (after, until], oldest first: a sale on its first day, and a bad day once it
// is over. The rest of the calendar is for pug to find.
func (s *Script) Notes(after, until time.Time) []Note {
	var out []Note
	for c := cycleOf(after); c <= cycleOf(until); c++ {
		for _, h := range happeningsIn(c) {
			n := Note{Start: h.start, End: h.end, Category: commonannotationsv1.Category_CATEGORY_INCIDENT}
			due := h.end
			switch h.kind {
			case onSale:
				n.Text, n.Emoji, n.Category = h.name, "🛍️", commonannotationsv1.Category_CATEGORY_CAMPAIGN
				due = h.start
			case cardsFail:
				n.Text, n.Emoji = fmt.Sprintf(cardsFailed[mod(rounds(c, 3), 3)], int(h.end.Sub(h.start).Hours())), "💳"
			case shopDown:
				n.Text, n.Emoji = shopWasDown[mod(rounds(c, 3), 3)], "🔌"
			case adsOff:
				n.Text, n.Emoji = adsWereOff[mod(rounds(c, 2), 3)], "💸"
			case versionOut: // one that needs no fix has no end, so it never comes due
				n.Text, n.Emoji = fmt.Sprintf("App %s crashed for many people until we fixed it.", h.name), "🔥"
				if mod(rounds(c, 3), 2) == 1 {
					n.Text = fmt.Sprintf("After the update to %s the app crashed for many people. %s fixed it.", h.name, fix(h.name))
				}
			case siteSends, productOut:
				continue
			}
			if due.After(after) && !due.After(until) {
				out = append(out, n)
			}
		}
	}
	return out
}
