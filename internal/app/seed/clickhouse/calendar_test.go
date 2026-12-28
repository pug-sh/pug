package seed

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
)

// onClock is a time such as "2026-11-25 17:00", in UTC, and the zero one for "".
func onClock(t *testing.T, s string) time.Time {
	t.Helper()
	if s == "" {
		return time.Time{}
	}
	at, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// TestCalendar pins a month of the shop, so that a day in the demo's past moves only when somebody means it to.
func TestCalendar(t *testing.T) {
	got := append(happeningsIn(cycleOf(onClock(t, "2026-11-25 00:00"))), happeningsIn(cycleOf(onClock(t, "2026-12-25 00:00")))...)
	for i, want := range []struct {
		kind             happeningKind
		start, end, name string
	}{
		{shopDown, "2026-11-25 17:00", "2026-11-25 22:30", ""},
		{versionOut, "2026-11-28 10:00", "", "3.10.0"},
		{onSale, "2026-12-02 00:00", "2026-12-07 00:00", "Holiday sale"},
		{siteSends, "2026-12-10 12:00", "2026-12-13 00:00", ""},
		{productOut, "2026-12-14 00:00", "2026-12-21 00:00", "Antler Chew Duo"},
		{adsOff, "2026-12-19 09:00", "2026-12-21 09:00", ""},
		{siteSends, "2026-12-25 09:00", "2026-12-28 00:00", ""},
	} {
		if i >= len(got) {
			t.Fatalf("%d things happen, want at least %d", len(got), i+1)
		}
		h := got[i]
		if h.kind != want.kind || !h.start.Equal(onClock(t, want.start)) || !h.end.Equal(onClock(t, want.end)) || h.name != want.name {
			t.Errorf("thing %d is kind %d, %q, from %s to %s, want kind %d, %q, from %s to %s", i, h.kind, h.name, h.start, h.end,
				want.kind, want.name, want.start, want.end)
		}
	}
	for i, want := range map[int]string{3: "https://www.reddit.com/", 6: "https://www.youtube.com/"} {
		if s := got[i].site; s == nil || s.links[0].referrer != want {
			t.Errorf("the visitors of thing %d come from %v, want %s", i, s, want)
		}
	}
}

// TestCalendarForTenYears checks what the boards and the notes lean on: any 30 days hold one sale, and nothing that sends people
// away or brings them in falls on one, or runs over the end of its cycle.
func TestCalendarForTenYears(t *testing.T) {
	from := cycleStart(18)
	var saleDays []time.Time
	kinds := map[happeningKind]int{}
	for c := 18; c < 18+122; c++ {
		things := happeningsIn(c)
		i := slices.IndexFunc(things, func(h happening) bool { return h.kind == onSale })
		if i < 0 {
			t.Fatalf("cycle %d has no sale", c)
		}
		sale := things[i]
		for d := sale.start; d.Before(sale.end); d = d.Add(oneDay) {
			saleDays = append(saleDays, d)
		}
		for i, h := range things {
			kinds[h.kind]++
			end := h.end
			if end.IsZero() {
				end = h.start
			}
			if h.start.Before(cycleStart(c)) || end.After(cycleStart(c+1)) {
				t.Errorf("cycle %d: %s to %s is outside of it", c, h.start, h.end)
			}
			if i > 0 && h.start.Before(things[i-1].start) {
				t.Errorf("cycle %d: thing %d begins before the one ahead of it", c, i)
			}
			if h.kind != onSale && h.kind != productOut && h.start.Before(sale.end) && end.After(sale.start) {
				t.Errorf("cycle %d: kind %d from %s falls on the sale", c, h.kind, h.start)
			}
		}
	}
	for d := range 3600 {
		start := from.Add(time.Duration(d) * oneDay)
		n := 0
		for _, day := range saleDays {
			if !day.Before(start) && day.Before(start.Add(30*oneDay)) {
				n++
			}
		}
		if n != 5 {
			t.Fatalf("the 30 days from %s hold %d days of a sale, want 5", start.Format(time.DateOnly), n)
		}
	}
	for _, k := range []happeningKind{onSale, siteSends, productOut, versionOut, cardsFail, shopDown, adsOff} {
		if kinds[k] < 40 {
			t.Errorf("kind %d happens %d times in ten years, want 40 at least", k, kinds[k])
		}
	}
}

// TestCalendarBeforeItsEpoch looks at the cycles before the first, which a longer history needs: its first day has people who have come
// for a year.
func TestCalendarBeforeItsEpoch(t *testing.T) {
	for c := -30; c < 30; c++ {
		if first, last := cycleOf(cycleStart(c)), cycleOf(cycleStart(c+1).Add(-1)); first != c || last != c {
			t.Errorf("cycle %d begins in cycle %d and ends in %d", c, first, last)
		}
		kinds := map[happeningKind]bool{}
		for _, h := range happeningsIn(c) {
			kinds[h.kind] = true
			if h.start.Before(cycleStart(c)) || h.end.After(cycleStart(c+1)) {
				t.Errorf("cycle %d: %s to %s is outside of it", c, h.start, h.end)
			}
		}
		if !kinds[onSale] || !kinds[siteSends] || !kinds[productOut] || !kinds[versionOut] {
			t.Errorf("cycle %d has no more than %v", c, kinds)
		}
	}
}

func TestHistoryStart(t *testing.T) {
	for _, tt := range []struct {
		now    string
		months int
		want   string
	}{
		{"2026-12-26 22:49", 6, "2026-06-25 00:00"},
		{"2026-12-25 00:00", 6, "2026-06-25 00:00"},
		{"2026-12-24 23:59", 6, "2026-05-26 00:00"},
		{"2026-12-26 22:49", 1, "2026-11-22 00:00"},
	} {
		got := HistoryStart(onClock(t, tt.now), tt.months)
		if !got.Equal(onClock(t, tt.want)) || !IsCycleStart(got) {
			t.Errorf("HistoryStart(%s, %d) = %s, the start of a cycle: %v, want %s", tt.now, tt.months, got, IsCycleStart(got), tt.want)
		}
		if IsCycleStart(got.Add(time.Second)) || IsCycleStart(got.Add(oneDay)) || IsCycleStart(got.Add(-time.Second)) {
			t.Errorf("a time beside %s passes for the start of a cycle", got)
		}
	}
}

// TestNotesOfHalfAYear pins what Biscuit writes from June to Christmas 2026.
func TestNotesOfHalfAYear(t *testing.T) {
	s := &Script{Start: onClock(t, "2026-06-25 00:00")}
	got := s.Notes(s.Start, onClock(t, "2026-12-26 22:49"))
	want := []struct{ start, end, emoji, text string }{
		{"2026-07-05 00:00", "2026-07-10 00:00", "🛍️", "Beach dogs sale"},
		{"2026-07-21 07:00", "2026-07-22 05:00", "💳", "Card payments on the website failed for 22 hours. A key had expired."},
		{"2026-07-27 10:00", "2026-07-29 11:00", "🔥", "App 3.6.0 crashed for many people until we fixed it."},
		{"2026-07-31 10:00", "2026-08-02 10:00", "💸", "No ads for two days. The card that pays for them had expired."},
		{"2026-08-04 00:00", "2026-08-09 00:00", "🛍️", "Dog days sale"},
		{"2026-09-03 00:00", "2026-09-08 00:00", "🛍️", "Back in stock sale"},
		{"2026-09-16 16:00", "2026-09-16 22:30", "🔌", "The shop was down all evening, after a server move."},
		{"2026-10-03 00:00", "2026-10-08 00:00", "🛍️", "Howl-oween sale"},
		{"2026-10-15 06:00", "2026-10-16 02:00", "💳", "Nobody could pay by card on the website for 20 hours. We had changed the checkout's settings."},
		{"2026-10-20 09:00", "2026-10-22 09:00", "💸", "The ads stopped for two days, until we had reworded one of them."},
		{"2026-10-26 10:00", "2026-10-28 12:00", "🔥", "After the update to 3.9.0 the app crashed for many people. 3.9.1 fixed it."},
		{"2026-11-02 00:00", "2026-11-07 00:00", "🛍️", "Sweater weather sale"},
		{"2026-11-25 17:00", "2026-11-25 22:30", "🔌", "The shop was down for about six hours. The database had run out of space."},
		{"2026-12-02 00:00", "2026-12-07 00:00", "🛍️", "Holiday sale"},
		{"2026-12-19 09:00", "2026-12-21 09:00", "💸", "Two days without ads. The month's budget was used up, so we raised it."},
	}
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) {
			t.Fatalf("%d notes, want %d: %v", len(got), len(want), got)
		}
		n, w := got[i], want[i]
		category := commonannotationsv1.Category_CATEGORY_INCIDENT
		if w.emoji == "🛍️" {
			category = commonannotationsv1.Category_CATEGORY_CAMPAIGN
		}
		if !n.Start.Equal(onClock(t, w.start)) || !n.End.Equal(onClock(t, w.end)) || n.Emoji != w.emoji || n.Text != w.text || n.Category != category {
			t.Errorf("note %d is %v, want %v", i, n, w)
		}
	}
}

// TestNotesForTenYears reads Biscuit's notes as the worker does, a few hours at a time: none comes before what it tells is over or, for
// a sale, before it begins, and no sentence comes back while the first still stands on the app's Notes page, which opens on three months.
func TestNotesForTenYears(t *testing.T) {
	s := &Script{Start: cycleStart(18)}
	until := s.Start.AddDate(10, 0, 0)
	out := map[string]time.Time{} // when each version came out
	for c := 18; c <= cycleOf(until); c++ {
		for _, h := range happeningsIn(c) {
			if h.kind == versionOut {
				out[h.name] = h.start
			}
		}
	}
	version := regexp.MustCompile(`\d+\.\d+\.\d+`)
	last, emojis, all := map[string]time.Time{}, map[string]int{}, 0
	const step = 7 * time.Hour // so that, over the days, one ends at every hour of the clock
	for at := s.Start; at.Before(until); at = at.Add(step) {
		now := at.Add(step)
		for _, n := range s.Notes(at, now) {
			all++
			emojis[n.Emoji]++
			due := n.End
			if n.Category == commonannotationsv1.Category_CATEGORY_CAMPAIGN {
				due = n.Start
			}
			if !due.After(at) || due.After(now) {
				t.Errorf("%q is due at %s, but came between %s and %s", n.Text, due, at, now)
			}
			if before, again := last[n.Text]; again && n.Start.Sub(before) < 150*oneDay {
				t.Errorf("%q comes on %s and again on %s", n.Text, before, n.Start)
			}
			last[n.Text] = n.Start
			for _, v := range version.FindAllString(n.Text, -1) {
				if at, ok := out[v]; !ok || at.After(now) {
					t.Errorf("%q names %s, which came out on %s", n.Text, v, at)
				}
			}
			if strings.Contains(n.Text, "%") {
				t.Errorf("a gap is left in %q", n.Text)
			}
		}
	}
	if once := s.Notes(s.Start, until); len(once) != all {
		t.Errorf("%d notes at once, and %d a few hours at a time", len(once), all)
	}
	for emoji, atLeast := range map[string]int{"🛍️": 120, "💳": 40, "🔌": 40, "🔥": 40, "💸": 60} {
		if emojis[emoji] < atLeast {
			t.Errorf("%d notes with %s in ten years, want %d at least", emojis[emoji], emoji, atLeast)
		}
	}
}

// TestLaunchedProducts gives each cycle of ten years a product of its own, whatever was sold before.
func TestLaunchedProducts(t *testing.T) {
	s := &Script{Start: cycleStart(18)}
	names, slugs, ids, skus := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range catalog {
		names[p.name], slugs[p.slug], ids[p.id], skus[p.sku] = true, true, true, true
	}
	for c := 18; c < 18+122; c++ {
		p := s.launched(c)
		if names[p.name] || slugs[p.slug] || ids[p.id] || skus[p.sku] {
			t.Errorf("the product of cycle %d is sold already: %v", c, p)
		}
		names[p.name], slugs[p.slug], ids[p.id], skus[p.sku] = true, true, true, true
		if p.category == "" || p.brand == "" || p.price <= 0 {
			t.Errorf("the product of cycle %d is unfinished: %v", c, p)
		}
	}
	for c, want := range map[int]string{23: "antler-chew-duo", 23 + 26: "antler-chew-duo-2", 23 + 52: "antler-chew-duo-3"} {
		if p := s.launched(c); p.slug != want {
			t.Errorf("the product of cycle %d is %q, want %q", c, p.slug, want)
		}
	}
}
