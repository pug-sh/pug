package trackinghealth

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/pug-sh/pug/internal/attribution"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const repeatedPageViews = healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_REPEATED_PAGE_VIEWS

// listedSite is one row of a check's answer.
type listedSite struct {
	Host           string
	Views, Repeats int64
	Start          time.Time
	Version        string
	Before         bool
}

// sitesIn returns the rows c lists.
func sitesIn(c *healthv1.TrackingCheck) []listedSite {
	var out []listedSite
	for _, s := range c.GetRepeatedPageViews().GetSites() {
		out = append(out, listedSite{
			s.GetHostname(), s.GetPageViewCount(), s.GetRepeatCount(), s.GetStartTime().AsTime(), s.GetBrowserSdkVersion(), s.GetBeforeFixedVersion(),
		})
	}
	return out
}

func TestRepeatedPageViewsCheck(t *testing.T) {
	const host = "shop.example.com"
	for _, tc := range []struct {
		name   string
		change func(*viewedSite)
		state  healthv1.TrackingCheckState
		judged int64
		want   listedSite // none when zero
	}{
		{"one repeat in ten", func(*viewedSite) {}, info, 1, listedSite{host, 100, 10, on(4, 0), "0.1.16", false}},
		{"fewer than one in ten", func(s *viewedSite) { s.pageViews = 101 }, ok, 1, listedSite{}},
		{"50 page views", func(s *viewedSite) { s.pageViews = 50 }, info, 1, listedSite{host, 50, 10, on(4, 0), "0.1.16", false}},
		{"49 page views", func(s *viewedSite) { s.pageViews = 49 }, ok, 0, listedSite{}},
		{"9 visitors", func(s *viewedSite) { s.visitors = 9 }, ok, 0, listedSite{}},
		{"repeats from 4 visitors", func(s *viewedSite) { s.repeaters = 4 }, ok, 1, listedSite{}},
		{"half from old releases", func(s *viewedSite) { s.oldRepeats = 5 }, warn, 1, listedSite{host, 100, 10, on(4, 0), "0.1.15", true}},
		{"fewer than half from old releases", func(s *viewedSite) { s.oldRepeats = 4 }, info, 1, listedSite{host, 100, 10, on(4, 0), "0.1.16", false}},
		{"from another SDK", func(s *viewedSite) { s.version = "" }, info, 1, listedSite{host, 100, 10, on(4, 0), "", false}},
		{"a version that holds an address", func(s *viewedSite) { s.version = "ana@example.com" }, info, 1, listedSite{host, 100, 10, on(4, 0), "[email]", false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := viewedSite{
				host: host, start: on(4, 0), pageViews: 100, visitors: 10,
				repeats: found{events: 10, first: on(5, 0), last: on(6, 0)}, repeaters: 5,
				oldVersion: "0.1.15", version: "0.1.16",
			}
			tc.change(&site)
			c := repeatedPageViewsCheck(300, []viewedSite{site})
			var want []listedSite
			if tc.want != (listedSite{}) {
				want = []listedSite{tc.want}
				seen(t, c, on(5, 0), on(6, 0))
			}
			if c.GetState() != tc.state || c.GetEventCount() != 10*int64(len(want)) {
				t.Errorf("state = %v with %d events, want %v with those of what it lists", c.GetState(), c.GetEventCount(), tc.state)
			}
			if diff := cmp.Diff(want, sitesIn(c)); diff != "" {
				t.Errorf("sites (-want +got):\n%s", diff)
			}
			d := c.GetRepeatedPageViews()
			if d.GetJudgedSiteCount() != tc.judged || d.GetPageViewCount() != 300 || d.GetFirstFixedVersion() != firstVersionWithoutRepeats {
				t.Errorf("details = %v, want %d sites judged, 300 page views and the first fixed version", d, tc.judged)
			}
		})
	}
}

// The site that comes after the twentieth adds nothing to what the check found.
func TestRepeatedPageViewsCheckListsTwentySites(t *testing.T) {
	site := func(host string, pageViews, repeats, oldRepeats int64, first time.Time) viewedSite {
		return viewedSite{
			host: host, start: on(1, 0), pageViews: pageViews, visitors: 50,
			repeats: found{events: repeats, first: first, last: first.Add(time.Hour)}, repeaters: 5, oldRepeats: oldRepeats,
		}
	}
	sites := []viewedSite{site("least.example.com", 1000, 100, 100, on(2, 0))}
	for i := range maxSites - 3 {
		sites = append(sites, site(fmt.Sprintf("%02d.example.com", i), 100, 20, 0, on(3, i)))
	}
	sites = append(sites,
		site("b.example.com", 100, 30, 0, on(4, 0)),
		site("a.example.com", 100, 30, 0, on(4, 0)),
		site("larger.example.com", 200, 60, 0, on(5, 0)))
	c := repeatedPageViewsCheck(5000, sites)
	got := sitesIn(c)
	if len(got) != maxSites {
		t.Fatalf("%d sites, want %d", len(got), maxSites)
	}
	for i, want := range []string{"larger.example.com", "a.example.com", "b.example.com", "00.example.com"} {
		if got[i].Host != want {
			t.Errorf("site %d = %s, want %s: the largest share first, then the most page views, then by name", i, got[i].Host, want)
		}
	}
	if want := int64(60 + 2*30 + (maxSites-3)*20); c.GetEventCount() != want || c.GetState() != info {
		t.Errorf("%d events, %v, want %d, INFO", c.GetEventCount(), c.GetState(), want)
	}
	seen(t, c, on(3, 0), on(5, 1))
	if d := c.GetRepeatedPageViews(); d.GetJudgedSiteCount() != maxSites+1 {
		t.Errorf("%d sites judged, want %d", d.GetJudgedSiteCount(), maxSites+1)
	}
}

// viewed is visitor's view of the page at url, as ingestion stores what the browser SDK sends.
func viewed(visitor string, at time.Time, url, version string) testutil.Event {
	page := attribution.Derive(attribution.Input{URL: url})
	return testutil.Event{Kind: "page_view", DistinctID: visitor, OccurTime: at, Auto: map[string]string{
		"$url": url, "$hostname": page.Hostname, "$pathname": page.Pathname, "$lib": "sdk-browser", "$sdkVersion": version,
	}}
}

// readerAt reads projectID's events in the window before now.
func (f *fixture) readerAt(now time.Time, timezone string) reader {
	return reader{ch: f.ch.Conn, project: Project{ID: projectID, Timezone: timezone}, from: now.Add(-window), to: now}
}

func TestCountRepeats(t *testing.T) {
	const s = time.Second
	// view is a page view of path, after the visit's first. Its host is the case's, unless path starts with one.
	type view struct {
		after  time.Duration
		path   string
		change func(*testutil.Event)
	}
	bot := func(e *testutil.Event) { e.Auto["$bot"] = "true" }
	cases := []struct {
		name           string
		views          []view
		counts, repeat int64
	}{
		{"again-within-10-seconds", []view{{0, "/a", nil}, {9999 * time.Millisecond, "/a", nil}}, 2, 1},
		{"again-after-10-seconds", []view{{0, "/a", nil}, {10 * s, "/a", nil}}, 2, 0},
		{"at-the-same-time", []view{{0, "/a", nil}, {0, "/a", nil}}, 2, 1},
		{"each-against-the-one-before", []view{{0, "/a", nil}, {6 * s, "/a", nil}, {12 * s, "/a", nil}}, 3, 2},
		{"another-page", []view{{0, "/a", nil}, {s, "/b", nil}}, 2, 0},
		{"another-page-between", []view{{0, "/a", nil}, {s, "/b", nil}, {2 * s, "/a", nil}}, 3, 0},
		{"another-visit", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.SessionID = "00000000-0000-4000-8000-000000000002" }}}, 2, 0},
		{"another-visitor", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.DistinctID = "u2" }}}, 2, 0},
		{"a-slash-at-the-end", []view{{0, "/a", nil}, {s, "/a/", nil}}, 2, 1},
		{"another-query", []view{{0, "/a?q=1", nil}, {s, "/a?q=2", nil}}, 2, 0},
		{"the-same-query", []view{{0, "/a?q=1", nil}, {s, "/a?q=1", nil}}, 2, 1},
		{"an-anchor", []view{{0, "/a", nil}, {s, "/a#price", nil}, {2 * s, "/a#top?x=1", nil}, {3 * s, "/a#faq/2", nil}}, 4, 3},
		{"another-hash-route", []view{{0, "/#/a", nil}, {s, "/#/b", nil}, {2 * s, "/#!/a", nil}, {3 * s, "/#!/b", nil}}, 4, 0},
		{"the-same-hash-route", []view{{0, "/#/a", nil}, {s, "/#/a/", nil}, {2 * s, "/#!/a", nil}, {3 * s, "/#/a?tab=2", nil}, {4 * s, "/#/a#price", nil}}, 5, 4},
		{"an-empty-hash-route", []view{{0, "/", nil}, {s, "/#/", nil}, {2 * s, "/#", nil}}, 3, 2},
		{"a-bot", []view{{0, "/a", bot}, {s, "/a", bot}, {2 * s, "/a", nil}}, 1, 0},
		{"another-event-between", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.Kind = "click" }}, {2 * s, "/a", nil}}, 2, 1},
		{"before-the-days-it-is-judged-by", []view{{-s, "/a", nil}, {0, "/a", nil}, {s, "/a", nil}}, 2, 1},
		{"upper-case", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.Auto["$hostname"] = strings.ToUpper(e.Auto["$hostname"]) }}}, 2, 1},
		{"a-dot-at-the-end", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.Auto["$hostname"] += "." }}}, 2, 1},
		{"another-project", []view{{0, "/a", nil}, {s, "/a", func(e *testutil.Event) { e.ProjectID = "p_other" }}}, 1, 0},
		{"late-arrival", []view{{2 * s, "/a", nil}, {s, "/a", nil}, {0, "/b", nil}}, 3, 1},
	}
	f := setup(t)
	start := on(10, 9)
	var events []testutil.Event
	sites := make([]viewedSite, len(cases))
	for i, tc := range cases {
		host := tc.name + ".example.com"
		sites[i] = viewedSite{host: host, start: start}
		for _, v := range tc.views {
			e := viewed("u1", start.Add(v.after), "https://"+host+v.path, firstVersionWithoutRepeats)
			if v.change != nil {
				v.change(&e)
			}
			events = append(events, e)
		}
	}
	// The days of one site begin before the others', and its last page view comes right after the same path on another site.
	// A visitor whom two releases report is one visitor.
	early, page := start.Add(-20*day24), "https://early.example.com/a"
	sites = append(sites, viewedSite{host: "early.example.com", start: early}, viewedSite{host: "other.example.com", start: start})
	events = append(events, viewed("u1", early, page, "0.1.14"), viewed("u1", early.Add(s), page, "0.1.15"), viewed("u1", early.Add(2*s), page, "0.1.15"),
		viewed("u2", early.Add(3*s), page, "0.1.15"), viewed("u1", start, "https://other.example.com/a", ""), viewed("u1", start.Add(s), page, "0.1.15"),
		viewed("u1", start, "https://unlisted.example.com/a", ""))
	f.insert(events...)

	if err := f.readerAt(on(11, 0), "UTC").countRepeats(t.Context(), sites); err != nil {
		t.Fatalf("countRepeats: %v", err)
	}
	for i, tc := range cases {
		if got := sites[i]; got.host != tc.name+".example.com" || !got.start.Equal(start) || got.pageViews != tc.counts || got.repeats.events != tc.repeat {
			t.Errorf("%s: %d page views, %d repeats, want %d, %d", tc.name, got.pageViews, got.repeats.events, tc.counts, tc.repeat)
		}
	}
	got := sites[len(cases)]
	if got.pageViews != 5 || got.visitors != 2 || got.repeats.events != 2 || got.repeaters != 1 || got.oldRepeats != 2 || !got.start.Equal(early) {
		t.Errorf("early = %+v, want 5 page views by 2 visitors since %v, and 2 repeats by one of them", got, early)
	}
	if !got.repeats.first.Equal(early.Add(s)) || !got.repeats.last.Equal(early.Add(2*s)) {
		t.Errorf("early: repeats from %v to %v, want 1 and 2 seconds after %v", got.repeats.first, got.repeats.last, early)
	}
	if got := sites[len(cases)+1]; got.pageViews != 1 || got.repeats.events != 0 || got.repeaters != 0 {
		t.Errorf("other = %+v, want 1 page view, no repeat", got)
	}
}

// A copy of an event that hasn't merged away yet is neither another page view nor a repeat.
func TestCountRepeatsLeavesOutCopies(t *testing.T) {
	f := setup(t)
	if err := f.ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	const url = "https://shop.example.com/a"
	once, again := viewed("u1", on(10, 9), url, "0.1.16"), viewed("u1", on(10, 9).Add(time.Second), url, "0.1.16")
	once.ProjectID, again.ProjectID, once.SessionID, again.SessionID = projectID, projectID, "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000001"
	once.EventID, again.EventID = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	for range 2 { // ClickHouse merges copies within one insert.
		testutil.InsertEvents(t.Context(), t, f.ch.Conn, once, again)
	}
	var stored uint64
	if err := f.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM events").Scan(&stored); err != nil || stored != 4 {
		t.Fatalf("%d events are stored, %v, want 4 to show anything about copies", stored, err)
	}
	sites := []viewedSite{{host: "shop.example.com", start: on(10, 0)}}
	if err := f.readerAt(on(11, 0), "UTC").countRepeats(t.Context(), sites); err != nil {
		t.Fatalf("countRepeats: %v", err)
	}
	if got := sites[0]; got.pageViews != 2 || got.repeats.events != 1 {
		t.Errorf("%d page views, %d repeats, want 2, 1", got.pageViews, got.repeats.events)
	}
}

// They don't help a site to enough page views either, or the days it is judged by would hold too few without them.
func TestSitesToJudgeLeavesOutCopies(t *testing.T) {
	f := setup(t)
	if err := f.ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	const url = "https://shop.example.com/"
	events := append(crowd(49, on(19, 0), url, ""), viewed("u0", on(5, 9), url, ""))
	f.insert(events...)
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, events[0]) // With the ID it has by now, as when an SDK sends it again.
	pageViews, sites, err := f.readerAt(on(20, 12), "UTC").sitesToJudge(t.Context())
	if err != nil {
		t.Fatalf("sitesToJudge: %v", err)
	}
	if pageViews != 51 {
		t.Fatalf("%d page views, want 51: without the copy this shows nothing", pageViews)
	}
	if len(sites) != 1 || !sites[0].start.Equal(on(5, 0)) {
		t.Errorf("sites = %+v, want the shop from March 5 on, whose page view makes 50 of them", sites)
	}
}

// crowd is a page view from each of n visitors, a minute apart, the first at at.
func crowd(n int, at time.Time, url, version string) []testutil.Event {
	out := make([]testutil.Event, n)
	for i := range out {
		out[i] = viewed(fmt.Sprintf("u%d", i), at.Add(time.Duration(i)*time.Minute), url, version)
	}
	return out
}

func TestSitesToJudge(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 31, 20, 0, 0, 0, time.UTC) // 01:30 on April 1 in Kolkata
	kolkata := zone(t, "Asia/Kolkata")
	week := time.Date(2026, 3, 26, 0, 0, 0, 0, kolkata)
	cases := []struct {
		host   string
		events func(url string) []testutil.Event
		start  time.Time // zero when it isn't judged
	}{
		{"50-views.example.com", func(url string) []testutil.Event { return crowd(50, week, url, "") }, week},
		{"all-today.example.com", func(url string) []testutil.Event { return crowd(50, now.Add(-time.Hour), url, "") }, week},
		{"49-views.example.com", func(url string) []testutil.Event { return crowd(49, week, url, "") }, time.Time{}},
		{"10-visitors.example.com", func(url string) []testutil.Event {
			return append(times(41, viewed("u0", week, url, "")), crowd(10, week, url, "")[1:]...)
		}, week},
		{"9-visitors.example.com", func(url string) []testutil.Event {
			return append(times(42, viewed("u0", week, url, "")), crowd(9, week, url, "")[1:]...)
		}, time.Time{}},
		// Its last 7 days hold too few, so it is judged from the day that makes 50 of them.
		{"few-views.example.com", func(url string) []testutil.Event {
			return append(crowd(49, week, url, ""), append(crowd(1, week.Add(-3*day24+time.Hour), url, ""), crowd(20, week.Add(-9*day24), url, "")...)...)
		}, week.Add(-3 * day24)},
		// The same visitors come every day, so it takes two more weeks to see 10 of them.
		{"few-visitors.example.com", func(url string) []testutil.Event {
			return append(times(60, viewed("u0", week, url, "")), crowd(10, week.Add(-14*day24+time.Hour), url, "")...)
		}, week.Add(-14 * day24)},
		// A minute before the project's midnight is the day before.
		{"before-midnight.example.com", func(url string) []testutil.Event {
			return append(crowd(49, week, url, ""), viewed("u0", week.Add(-time.Minute), url, ""))
		}, week.Add(-day24)},
		// The window holds only the end of its first day.
		{"first-day.example.com", func(url string) []testutil.Event { return crowd(50, now.Add(-window), url, "") }, now.Add(-window)},
		{"before-the-window.example.com", func(url string) []testutil.Event {
			return append(crowd(49, week, url, ""), viewed("u0", now.Add(-window-time.Millisecond), url, ""))
		}, time.Time{}},
		{"after-the-window.example.com", func(url string) []testutil.Event { return append(crowd(49, week, url, ""), viewed("u0", now, url, "")) }, time.Time{}},
		{"bots.example.com", func(url string) []testutil.Event {
			out := crowd(50, week, url, "")
			for _, e := range out {
				e.Auto["$bot"] = "true"
			}
			return out
		}, time.Time{}},
		{"clicks.example.com", func(url string) []testutil.Event {
			out := crowd(50, week, url, "")
			for i := range out {
				out[i].Kind = "click"
			}
			return out
		}, time.Time{}},
		{"another-project.example.com", func(url string) []testutil.Event {
			out := crowd(50, week, url, "")
			for i := range out {
				out[i].ProjectID = "p_other"
			}
			return out
		}, time.Time{}},
		{"localhost", func(url string) []testutil.Event { return crowd(60, week, url, "") }, time.Time{}},
		{"192.0.2.1", func(url string) []testutil.Event { return crowd(60, week, url, "") }, time.Time{}},
	}
	var events []testutil.Event
	want := map[string]time.Time{}
	for _, tc := range cases {
		events = append(events, tc.events("https://"+tc.host+"/")...)
		if !tc.start.IsZero() {
			want[tc.host] = tc.start.UTC()
		}
	}
	// An app sends no host, and one that comes in capitals too, or with the dot that a DNS name may end in, is the same site.
	mixed := crowd(50, week, "https://mixed.example.com/", "")
	for i, e := range mixed[:30] {
		e.Auto["$hostname"] = []string{"MIXED.example.com", "mixed.example.com."}[i%2]
	}
	want["mixed.example.com"] = week.UTC()
	f.insert(append(append(events, mixed...), crowd(60, week, "/products", "")...)...)

	pageViews, sites, err := f.readerAt(now, "Asia/Kolkata").sitesToJudge(t.Context())
	if err != nil {
		t.Fatalf("sitesToJudge: %v", err)
	}
	got := map[string]time.Time{}
	for _, s := range sites {
		got[s.host] = s.start.UTC()
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("sites and the start of their days (-want +got):\n%s", diff)
	}
	// Those of each case that people sent in the window, those on the two hosts that nobody else can visit included.
	if want := int64(50 + 50 + 49 + 50 + 50 + 70 + 70 + 50 + 50 + 49 + 49 + 60 + 60 + 50); pageViews != want {
		t.Errorf("%d page views, want %d", pageViews, want)
	}
}

// With more sites than the check judges, those with the most page views go first, but none that has too few to be judged, or
// isn't on the public web, takes another's place.
func TestSitesToJudgeAreTheBusiest(t *testing.T) {
	f := setup(t)
	now := on(20, 12)
	var events []testutil.Event
	for i := range maxJudgedSites + 1 {
		events = append(events, crowd(50+min(i, 1), on(19, 0), fmt.Sprintf("https://s%03d.example.com/", i), "")...)
		events = append(events, crowd(52, on(19, 0), fmt.Sprintf("https://s%03d.internal/", i), "")...)
	}
	f.insert(append(events, times(200, viewed("u1", on(19, 0), "https://one-visitor.example.com/", ""))...)...)
	pageViews, sites, err := f.readerAt(now, "UTC").sitesToJudge(t.Context())
	if err != nil {
		t.Fatalf("sitesToJudge: %v", err)
	}
	if want := int64(50 + maxJudgedSites*51 + (maxJudgedSites+1)*52 + 200); pageViews != want {
		t.Errorf("%d page views, want %d from all of them", pageViews, want)
	}
	if len(sites) != maxJudgedSites {
		t.Fatalf("%d sites, want %d", len(sites), maxJudgedSites)
	}
	for _, s := range sites {
		if s.host == "s000.example.com" || s.host == "one-visitor.example.com" {
			t.Errorf("%s is judged, want the %d others", s.host, maxJudgedSites)
		}
	}
}

// twice is n page views, each with a repeat a second later: 2*n in all, from n visitors.
func twice(n int, at time.Time, url, version string) []testutil.Event {
	out := crowd(n, at, url, version)
	for _, e := range out[:n:n] {
		e.OccurTime = e.OccurTime.Add(time.Second)
		out = append(out, e)
	}
	return out
}

// An update shows once more than half of a site's latest page views come from a release that counts each page once.
func TestRepeatedPageViewsAfterAnUpdate(t *testing.T) {
	f := setup(t)
	now := on(20, 12)
	const before, since = "0.1.15", firstVersionWithoutRepeats
	page := func(host string) string { return "https://" + host + "/" }
	f.insert(slices.Concat(
		twice(40, on(15, 0), page("ten-of-20.example.com"), before), crowd(10, on(19, 0), page("ten-of-20.example.com"), since),
		// Now 11 of them come from the new release, and those alone are too few to judge it by.
		twice(40, on(15, 0), page("eleven-of-20.example.com"), before), crowd(11, on(19, 0), page("eleven-of-20.example.com"), since),
		twice(40, on(15, 0), page("updated.example.com"), before), crowd(50, on(19, 0), page("updated.example.com"), since),
		// What repeats after the update has another cause.
		twice(40, on(15, 0), page("still.example.com"), before), twice(25, on(19, 0), page("still.example.com"), since),
		// An event without a version tells nothing about an update.
		twice(40, on(15, 0), page("other-sdk.example.com"), before), crowd(20, on(19, 0), page("other-sdk.example.com"), ""),
	)...)
	c := f.check(Project{Timezone: "UTC"}, now, repeatedPageViews)
	want := []listedSite{
		{"still.example.com", 50, 25, on(14, 0), since, false},
		{"ten-of-20.example.com", 90, 40, on(14, 0), before, true},
		{"other-sdk.example.com", 100, 40, on(14, 0), before, true},
	}
	if diff := cmp.Diff(want, sitesIn(c)); diff != "" {
		t.Errorf("sites (-want +got):\n%s", diff)
	}
	if d := c.GetRepeatedPageViews(); c.GetState() != warn || c.GetEventCount() != 105 || d.GetJudgedSiteCount() != 4 || d.GetPageViewCount() != 90+91+130+130+100 {
		t.Errorf("check = %v, want WARN over 105 repeats, with 4 sites judged by all 541 page views", c)
	}
	seen(t, c, on(15, 0).Add(time.Second), on(19, 0).Add(24*time.Minute+time.Second))
}

func TestRepeatedPageViewsNamesTheRelease(t *testing.T) {
	f := setup(t)
	now := on(20, 12)
	sentBy := func(lib, version string) func(*testutil.Event) {
		return func(e *testutil.Event) {
			e.Auto["$lib"], e.Auto["$sdkVersion"] = lib, version
			if lib == "" {
				delete(e.Auto, "$lib")
			}
		}
	}
	cases := []struct {
		host    string
		change  func(*testutil.Event)
		version string
		before  bool
	}{
		{"last-old.example.com", sentBy("sdk-browser", "0.1.15"), "0.1.15", true},
		{"no-lib.example.com", sentBy("", "0.1.9"), "0.1.9", true}, // The browser SDK names itself since 0.1.10.
		{"fixed.example.com", sentBy("sdk-browser", firstVersionWithoutRepeats), firstVersionWithoutRepeats, false},
		{"later.example.com", sentBy("sdk-browser", "0.3.2"), "0.3.2", false},
		{"much-later.example.com", sentBy("sdk-browser", "1.0.0"), "1.0.0", false},
		{"own-build.example.com", sentBy("sdk-browser", "dev"), "dev", false},
		{"by-hand.example.com", sentBy("", ""), "", false},
		{"other-sdk.example.com", sentBy("sdk-node", "0.1.9"), "", false},
	}
	var events []testutil.Event
	for _, tc := range cases {
		for _, e := range twice(25, on(19, 0), "https://"+tc.host+"/", "") {
			tc.change(&e)
			events = append(events, e)
		}
	}
	// During an update, most of the repeats still come from the old releases, and most of those from one. Later most come
	// from the others, though not as many from any of them. The site's own code can be one of those.
	const updating, mostlyUpdated, ownCode = "https://updating.example.com/", "https://mostly-updated.example.com/", "https://own-code.example.com/"
	byHand := twice(18, on(18, 1), ownCode, "")
	for i := range byHand {
		sentBy("", "")(&byHand[i])
	}
	f.insert(slices.Concat(events,
		twice(5, on(18, 0), updating, "0.1.9"), twice(20, on(18, 1), updating, "0.1.15"), twice(10, on(18, 2), updating, "0.1.3"), twice(24, on(18, 3), updating, firstVersionWithoutRepeats),
		crowd(10, on(19, 0), updating, "0.1.15"),
		twice(20, on(18, 0), mostlyUpdated, "0.1.15"), twice(13, on(18, 1), mostlyUpdated, "0.3.2"), twice(12, on(18, 2), mostlyUpdated, "0.4.0"),
		crowd(10, on(19, 0), mostlyUpdated, "0.1.15"),
		twice(20, on(18, 0), ownCode, "0.1.15"), byHand, twice(12, on(18, 2), ownCode, firstVersionWithoutRepeats),
		crowd(10, on(19, 0), ownCode, "0.1.15"))...)
	got := map[string]listedSite{}
	c := f.check(Project{}, now, repeatedPageViews)
	for _, s := range sitesIn(c) {
		got[s.Host] = s
	}
	for _, tc := range cases {
		if s := got[tc.host]; s.Repeats != 25 || s.Version != tc.version || s.Before != tc.before {
			t.Errorf("%s = %+v, want 25 repeats from %q, before the fixed version: %t", tc.host, s, tc.version, tc.before)
		}
	}
	if s := got["updating.example.com"]; s.Repeats != 59 || s.Version != "0.1.15" || !s.Before {
		t.Errorf("updating = %+v, want 59 repeats, most of them from 0.1.15", s)
	}
	if s := got["mostly-updated.example.com"]; s.Repeats != 45 || s.Version != "0.3.2" || s.Before {
		t.Errorf("mostly updated = %+v, want 45 repeats, most of them from releases with the fix, and of those from 0.3.2", s)
	}
	if s := got["own-code.example.com"]; s.Repeats != 50 || s.Version != "" || s.Before {
		t.Errorf("own code = %+v, want 50 repeats, fewer than half of them from 0.1.15, and most of the others from no browser SDK", s)
	}
}

// An app has no sites to judge, and neither has a Flutter app on the web, whose page views carry a route instead of a URL.
// Until a site has enough page views, nobody can tell.
func TestRepeatedPageViewsWithoutEnough(t *testing.T) {
	f := setup(t)
	now := on(20, 12)
	f.insert(twice(30, on(19, 0), "/products", "0.1.9")...)
	c := f.check(Project{}, now, repeatedPageViews)
	if d := c.GetRepeatedPageViews(); c.GetState() != ok || d.GetPageViewCount() != 0 || d.GetJudgedSiteCount() != 0 || d.GetFirstFixedVersion() != firstVersionWithoutRepeats {
		t.Errorf("without a site: %v, want OK, no page views and no site judged", c)
	}
	f.insert(twice(24, on(19, 0), "https://shop.example.com/", "0.1.15")...)
	c = f.check(Project{}, now, repeatedPageViews)
	if d := c.GetRepeatedPageViews(); c.GetState() != ok || d.GetPageViewCount() != 48 || d.GetJudgedSiteCount() != 0 {
		t.Errorf("with 48 page views: %v, want OK with no site judged", c)
	}
}
