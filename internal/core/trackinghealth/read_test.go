package trackinghealth

import (
	"fmt"
	"slices"
	"testing"
	"time"

	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const projectID = "p_health"

// fixture inserts events into a fresh ClickHouse and checks them.
type fixture struct {
	t   *testing.T
	svc *Service
	ch  *testutil.TestClickHouse
	n   int
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	return &fixture{t: t, svc: NewService(ch.Conn, nil), ch: ch}
}

// insert stores events, each with a UUID of its own and, unless it says
// otherwise, in projectID and one session.
func (f *fixture) insert(events ...testutil.Event) {
	f.t.Helper()
	for i := range events {
		f.n++
		events[i].EventID = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n)
		if events[i].ProjectID == "" {
			events[i].ProjectID = projectID
		}
		if events[i].DistinctID == "" {
			events[i].DistinctID = "u1"
		}
		if events[i].SessionID == "" {
			events[i].SessionID = "00000000-0000-4000-8000-000000000001"
		}
	}
	testutil.InsertEvents(f.t.Context(), f.t, f.ch.Conn, events...)
}

// sent is n page views a visitor sent, dated at and arriving ahead earlier.
type sent struct {
	visitor string
	n       int
	at      time.Time
	ahead   time.Duration
}

// arrive stores events with an arrival time of their own, which ingestion
// leaves to ClickHouse.
func (f *fixture) arrive(events ...sent) {
	f.t.Helper()
	batch, err := f.ch.Conn.PrepareBatch(f.t.Context(),
		"INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, insert_time)")
	if err != nil {
		f.t.Fatalf("prepare the insert: %v", err)
	}
	for _, e := range events {
		for range e.n {
			f.n++
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n)
			if err := batch.Append(id, projectID, e.visitor, "page_view", id, e.at, e.at.Add(-e.ahead)); err != nil {
				f.t.Fatalf("append an event: %v", err)
			}
		}
	}
	if err := batch.Send(); err != nil {
		f.t.Fatalf("insert events: %v", err)
	}
}

// visitors is n visitors, each sending one page view as e does.
func visitors(n int, e sent) []sent {
	out := make([]sent, n)
	for i := range out {
		out[i] = e
		out[i].visitor, out[i].n = fmt.Sprintf("%s-%d", e.visitor, i), 1
	}
	return out
}

// check runs every check on projectID, created long before the window unless
// a test needs otherwise, and returns the one of kind.
func (f *fixture) check(p Project, now time.Time, kind healthv1.TrackingCheckKind) *healthv1.TrackingCheck {
	f.t.Helper()
	if p.ID == "" {
		p.ID = projectID
	}
	if p.CreateTime.IsZero() {
		p.CreateTime = now.Add(-1000 * 24 * time.Hour)
	}
	resp, err := f.svc.Check(f.t.Context(), p, now)
	if err != nil {
		f.t.Fatalf("Check: %v", err)
	}
	for _, c := range resp.GetChecks() {
		if c.GetKind() == kind {
			return c
		}
	}
	f.t.Fatalf("no %v check in %v", kind, resp)
	return nil
}

// page is a page view at at, carrying $platform and $sdkVersion when set.
func page(at time.Time, url, platform, version string) testutil.Event {
	auto := map[string]string{"$url": url}
	if platform != "" {
		auto["$platform"] = platform
	}
	if version != "" {
		auto["$sdkVersion"] = version
	}
	return testutil.Event{Kind: "page_view", Auto: auto, OccurTime: at}
}

// times returns n copies of e.
func times(n int, e testutil.Event) []testutil.Event {
	out := make([]testutil.Event, n)
	for i := range out {
		out[i] = e
	}
	return out
}

const day24 = 24 * time.Hour

func seen(t *testing.T, c *healthv1.TrackingCheck, first, last time.Time) {
	t.Helper()
	if got := c.GetOldestEventTime().AsTime(); !got.Equal(first) {
		t.Errorf("oldest event = %v, want %v", got, first)
	}
	if got := c.GetNewestEventTime().AsTime(); !got.Equal(last) {
		t.Errorf("newest event = %v, want %v", got, last)
	}
}

func TestCheckOfAProjectWithNoEvents(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	created := now.Add(-5 * day24)
	resp, err := f.svc.Check(t.Context(), Project{ID: projectID, CreateTime: created, Timezone: "UTC"}, now)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !resp.GetStartTime().AsTime().Equal(now.Add(-30*day24)) || !resp.GetEndTime().AsTime().Equal(now) {
		t.Errorf("window = %v to %v, want the 30 days before %v", resp.GetStartTime(), resp.GetEndTime(), now)
	}
	want := []healthv1.TrackingCheckKind{
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_BEFORE_PROJECT,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_STOPPED_EVENTS,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_NONSTANDARD_NAMES,
		healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_REPEATED_PAGE_VIEWS,
	}
	if len(resp.GetChecks()) != len(want) {
		t.Fatalf("%d checks, want %d", len(resp.GetChecks()), len(want))
	}
	for i, c := range resp.GetChecks() {
		if c.GetKind() != want[i] || c.GetState() != ok || c.GetEventCount() != 0 || c.HasOldestEventTime() || c.HasNewestEventTime() {
			t.Errorf("check %d = %v, want %v OK with no count or times", i, c, want[i])
		}
		if !c.HasDetails() {
			t.Errorf("check %d has no details, want them on OK too", i)
		}
	}
	if got := resp.GetChecks()[0].GetOldBrowserSdk().GetFirstFixedVersion(); got != "0.0.4" {
		t.Errorf("first fixed version = %q, want 0.0.4", got)
	}
	if got := resp.GetChecks()[3].GetBeforeProject().GetProjectCreateTime().AsTime(); !got.Equal(created) {
		t.Errorf("project create time = %v, want %v", got, created)
	}
}

func TestOldBrowserSDKFindsThePugWebReleasesWithoutPlatform(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	site := "https://shop.example.com/"
	other := page(now.Add(-day24), site, "", "0.0.2")
	other.ProjectID = "p_other"
	f.insert(times(3, page(now.Add(-2*day24), site, "", "0.0.2"))...)
	f.insert(
		page(now.Add(-day24), site, "", "0.0.3"),
		page(now.Add(-3*day24), site, "", "0.0.1"),
		// The first release that sends $platform.
		page(now.Add(-day24), site, "web", "0.0.4"),
		// An app that shows a web page, at a version pug-web had too.
		page(now.Add(-day24), site, "android", "0.0.3"),
		// An API caller that reports a page without $platform.
		page(now.Add(-day24), site, "", ""),
		page(now.Add(-day24), site, "", "2.1.0"),
		// A server's SDK, at a version pug-web had too.
		testutil.Event{Kind: "order_paid", Auto: map[string]string{"$url": site, "$lib": "sdk-go", "$sdkVersion": "0.0.2"}, OccurTime: now.Add(-day24)},
		// An app's screen isn't a web page.
		testutil.Event{Kind: "app_open", Auto: map[string]string{"$url": "shop://cart", "$sdkVersion": "0.0.2"}, OccurTime: now.Add(-day24)},
		testutil.Event{Kind: "crawler_request", Auto: map[string]string{"$url": site}, OccurTime: now.Add(-day24)},
		// Outside the window.
		page(now.Add(-40*day24), site, "", "0.0.2"),
		page(now.Add(time.Minute), site, "", "0.0.2"),
		other,
	)

	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK)
	if c.GetState() != warn || c.GetEventCount() != 5 {
		t.Errorf("state = %v, count = %d, want WARN over the window's 5", c.GetState(), c.GetEventCount())
	}
	seen(t, c, now.Add(-3*day24), now.Add(-day24))
	type version struct {
		version string
		events  int64
	}
	var got []version
	for _, v := range c.GetOldBrowserSdk().GetVersions() {
		got = append(got, version{v.GetVersion(), v.GetEventCount()})
	}
	want := []version{{"0.0.2", 3}, {"0.0.1", 1}, {"0.0.3", 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("versions = %v, want %v", got, want)
	}
}

// place is an EmailAddressPlace a test can compare.
type place struct {
	kind                        healthv1.EmailAddressPlaceKind
	name                        string
	events, addresses, external int64
}

const (
	property  = healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY
	clickText = healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_CLICK_TEXT
	pageURL   = healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_URL
)

func places(c *healthv1.TrackingCheck) []place {
	var out []place
	for _, p := range c.GetEmailAddresses().GetPlaces() {
		out = append(out, place{p.GetKind(), p.GetName(), p.GetEventCount(), p.GetAddressCount(), p.GetExternalAddressCount()})
	}
	return out
}

func TestEmailAddressesCountsPlacesNotValues(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	at := func(d int) time.Time { return now.Add(-time.Duration(d) * day24) }
	custom := func(kind string, d int, props map[string]string) testutil.Event {
		return testutil.Event{Kind: kind, Custom: props, OccurTime: at(d)}
	}
	signup := custom("signup", 1, map[string]string{"email": "Ana@Example.org"})
	signup.Auto = map[string]string{"$url": "https://shop.example.com/u/Cy@Example.org"}
	// Not addresses on their own.
	feedback := custom("feedback", 1, map[string]string{"note": "write to hello@example.net", "reply": "hello@example.net please"})
	feedback.Auto = map[string]string{"$url": "https://shop.example.com/help"}
	f.insert(
		signup,
		feedback,
		custom("signup", 2, map[string]string{"email": "ana@example.org"}),
		custom("signup", 3, map[string]string{"email": "bo@example.org"}),
		custom("contact_shown", 4, map[string]string{"contact": "hello@example.net"}),
		custom("contact_shown", 5, map[string]string{"contact": "hello@example.net"}),
		custom("click", 6, map[string]string{"text": "hello@example.net", "tag": "a"}),
		// A text property, but not a click's.
		custom("share", 7, map[string]string{"text": "di@example.org"}),
		page(at(8), "https://shop.example.com/signup?email=cy%40example.org", "web", ""),
		page(at(9), "https://shop.example.com/u/Cy@Example.org", "web", ""),
		page(at(1), "https://shop.example.com/pricing", "web", ""),
		custom("signup", 40, map[string]string{"email": "old@example.org"}),
	)

	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if c.GetState() != warn {
		t.Errorf("state = %v, want WARN: one property holds two people's addresses", c.GetState())
	}
	// An event with an address in two places counts once.
	if c.GetEventCount() != 9 {
		t.Errorf("count = %d, want 9 events", c.GetEventCount())
	}
	seen(t, c, at(9), at(1))
	want := []place{
		{property, "email", 3, 2, 2},
		{pageURL, "", 3, 1, 1},
		{property, "contact", 2, 1, 1},
		{clickText, "", 1, 1, 1},
		{property, "text", 1, 1, 1},
	}
	if got := places(c); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("places = %v,\nwant %v", got, want)
	}
}

func TestEmailAddressesOfOnePlace(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	// custom is an event of kind on the page at url, with one custom property.
	custom := func(kind, url, name, value string) testutil.Event {
		e := testutil.Event{Kind: kind, Custom: map[string]string{name: value}, OccurTime: now.Add(-day24)}
		if url != "" {
			e.Auto = map[string]string{"$url": url}
		}
		return e
	}
	view := func(url string) testutil.Event { return page(now.Add(-day24), url, "web", "") }
	site := "https://www.shop.example.com/contact"
	for _, tc := range []struct {
		name   string
		events []testutil.Event
		state  healthv1.TrackingCheckState
		total  int64
		places []place
	}{
		{
			"the site's own addresses",
			[]testutil.Event{
				custom("click", site, "text", "sales@shop.example.com"),
				custom("click", "https://WWW.Shop.Example.com/", "text", "help@example.com"),
				custom("contact_shown", site, "contact", "press@mail.example.com"),
				view("https://shop.example.com/thanks?to=orders@example.com"),
			},
			info, 4, []place{{clickText, "", 2, 2, 0}, {property, "contact", 1, 1, 0}, {pageURL, "", 1, 1, 0}},
		},
		{
			"one address beside the site's own",
			[]testutil.Event{
				custom("click", site, "text", "sales@example.com"),
				custom("click", site, "text", "help@example.com"),
				custom("click", site, "text", "shop@example.net"),
			},
			info, 3, []place{{clickText, "", 3, 3, 1}},
		},
		{
			"people's addresses beside the site's own",
			[]testutil.Event{
				custom("click", site, "text", "sales@example.com"),
				custom("click", site, "text", "ana@example.org"),
				custom("click", site, "text", "bo@example.org"),
			},
			warn, 3, []place{{clickText, "", 3, 3, 2}},
		},
		{
			"one address on its own site and on another",
			[]testutil.Event{
				custom("click", site, "text", "sales@example.com"),
				custom("click", "https://blog.example.net/", "text", "Sales@Example.com"),
			},
			info, 2, []place{{clickText, "", 2, 1, 1}},
		},
		{
			"the site's own and another's in one URL",
			[]testutil.Event{view("https://shop.example.com/invite?from=orders@example.com&to=ana@example.org")},
			info, 1, []place{{pageURL, "", 1, 2, 1}},
		},
		{
			"addresses with no page to be the site's of",
			[]testutil.Event{custom("signup", "", "email", "ana@example.org"), custom("signup", "", "email", "bo@example.org")},
			warn, 2, []place{{property, "email", 2, 2, 2}},
		},
		{
			// pug-web cuts a dead_click's text at 20 characters.
			"a contact link's dead click",
			[]testutil.Event{custom("click", site, "text", "customers@example.net"), custom("dead_click", site, "text", "customers@example.ne")},
			info, 1, []place{{clickText, "", 1, 1, 1}},
		},
		{
			"another property of a click",
			[]testutil.Event{custom("click", site, "label", "ana@example.org"), custom("dead_click", site, "label", "ana@example.org")},
			info, 2, []place{{property, "label", 2, 1, 1}},
		},
		{
			"one address behind two encoded paths",
			[]testutil.Event{
				view("https://shop.example.com/login?next=%2Fwelcome%3Femail%3Dana%40example.org"),
				view("https://shop.example.com/login?next=%2Fcart%3Femail%3Dana%40example.org"),
			},
			info, 2, []place{{pageURL, "", 2, 1, 1}},
		},
		{
			// Decoded once, each path is still encoded: %2Fcart%3Femail%3Dana@example.org.
			"one address behind two paths encoded twice",
			[]testutil.Event{
				view("https://shop.example.com/login?next=%252Fwelcome%253Femail%253Dana@example.org"),
				view("https://shop.example.com/login?next=%252Fcart%253Femail%253Dana@example.org"),
			},
			info, 2, []place{{pageURL, "", 2, 1, 1}},
		},
		{
			"a property named by an address",
			[]testutil.Event{custom("signup", site, "ana@example.org", "bo@example.net")},
			info, 1, []place{{property, "[email]", 1, 1, 1}},
		},
		{
			"handles in encoded URLs",
			[]testutil.Event{
				view("https://shop.example.com/share?u=https%3A%2F%2Fblog.example.net%2F%40ana.roe"),
				view("https://shop.example.com/share?u=https%3A%2F%2Fblog.example.net%2F%40bo.doe"),
			},
			ok, 0, nil,
		},
		{
			"every address in a URL",
			[]testutil.Event{
				view("https://shop.example.com/invite?from=cy@example.org&to=ana@example.org&cc=ANA@example.org"),
				view("https://shop.example.com/invite?from=cy@example.org&to=bo@example.org"),
			},
			warn, 2, []place{{pageURL, "", 2, 3, 3}},
		},
		{
			"one address in each of two places",
			[]testutil.Event{custom("signup", site, "email", "ana@example.org"), custom("signup", site, "backup", "bo@example.org")},
			info, 2, []place{{property, "backup", 1, 1, 1}, {property, "email", 1, 1, 1}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.insert(tc.events...)
			c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
			if c.GetState() != tc.state || c.GetEventCount() != tc.total {
				t.Errorf("state = %v, count = %d, want %v, %d", c.GetState(), c.GetEventCount(), tc.state, tc.total)
			}
			if got := places(c); fmt.Sprint(got) != fmt.Sprint(tc.places) {
				t.Errorf("places = %v, want %v", got, tc.places)
			}
		})
	}
}

// A site that stops sending people's addresses keeps its WARN until they leave
// the window, while its contact link is still clicked: the times of the
// external addresses alone show that they stopped.
func TestEmailAddressesDatesTheExternalOnes(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	at := func(d int) time.Time { return now.Add(-time.Duration(d) * day24) }
	event := func(kind string, d int, name, address string) testutil.Event {
		return testutil.Event{
			Kind: kind, Auto: map[string]string{"$url": "https://shop.example.com/"},
			Custom: map[string]string{name: address}, OccurTime: at(d),
		}
	}
	f.insert(
		event("signup", 9, "email", "ana@example.org"),
		event("signup", 8, "email", "bo@example.org"),
		event("click", 6, "text", "bo@example.org"),
		event("click", 5, "text", "cy@example.org"),
		event("click", 7, "text", "ana@example.org"),
		event("click", 1, "text", "sales@example.com"),
		event("contact_shown", 2, "contact", "help@example.com"),
	)
	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if c.GetState() != warn {
		t.Errorf("state = %v, want WARN", c.GetState())
	}
	seen(t, c, at(9), at(1))
	want := []place{{clickText, "", 4, 4, 3}, {property, "email", 2, 2, 2}, {property, "contact", 1, 1, 0}}
	if got := places(c); !slices.Equal(got, want) {
		t.Fatalf("places = %v, want %v", got, want)
	}
	got := c.GetEmailAddresses().GetPlaces()
	for i, want := range []time.Time{at(5), at(8)} {
		if newest := got[i].GetNewestExternalAddressTime().AsTime(); !newest.Equal(want) {
			t.Errorf("%v: newest external address = %v, want %v", got[i].GetKind(), newest, want)
		}
	}
	if got[2].HasNewestExternalAddressTime() {
		t.Errorf("the site's own address: newest external address = %v, want none", got[2].GetNewestExternalAddressTime().AsTime())
	}
}

func TestEmailAddressesListsPeoplesFirst(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for i := range 20 {
		events = append(events, times(3, testutil.Event{
			Kind:      "contact_shown",
			Custom:    map[string]string{fmt.Sprintf("p%02d", i): "hello@example.net"},
			OccurTime: now.Add(-day24),
		})...)
	}
	f.insert(events...)
	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if got := places(c); c.GetState() != info || len(got) != 20 {
		t.Errorf("one address a place: state = %v with %d places, want INFO with 20", c.GetState(), len(got))
	}

	// The place with the fewest events, and the only one with two addresses that
	// aren't the site's own, and one with more events that holds two of those.
	own := page(now.Add(-day24), "https://shop.example.com/", "web", "")
	own.Custom = map[string]string{"contact": "sales@example.com"}
	f.insert(times(3, own)...)
	own.Custom = map[string]string{"contact": "help@example.com"}
	f.insert(
		own,
		testutil.Event{Kind: "signup", Custom: map[string]string{"zz": "ana@example.org"}, OccurTime: now.Add(-day24)},
		testutil.Event{Kind: "signup", Custom: map[string]string{"zz": "bo@example.org"}, OccurTime: now.Add(-day24)},
	)
	c = f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if c.GetState() != warn || c.GetEventCount() != 66 {
		t.Errorf("state = %v, count = %d, want WARN over every place's 66", c.GetState(), c.GetEventCount())
	}
	got := places(c)
	if len(got) != 20 {
		t.Fatalf("%d places, want the first 20 of 22", len(got))
	}
	want := []place{{property, "zz", 2, 2, 2}, {property, "contact", 4, 2, 0}, {property, "p00", 3, 1, 1}}
	if !slices.Equal(got[:3], want) {
		t.Errorf("first places = %v, want %v", got[:3], want)
	}
}

func TestClocksAheadJudgesADay(t *testing.T) {
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	from := now.Add(-30 * day24)
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	noon := day.Add(12 * time.Hour)
	const late = 5 * time.Minute
	onTime := func(n int, at time.Time) []sent {
		return visitors(n, sent{visitor: "on-time", at: at, ahead: late - time.Millisecond})
	}
	for _, tc := range []struct {
		name                 string
		events               [][]sent
		state                healthv1.TrackingCheckState
		ahead, future, total int64
		share                float64
	}{
		{"none ahead", [][]sent{onTime(100, noon)}, ok, 0, 0, 100, 0},
		{"one event ahead", [][]sent{onTime(100, noon), {{visitor: "ahead", n: 1, at: noon, ahead: late}}}, info, 1, 0, 101, 0},
		{"5% of a day ahead", [][]sent{onTime(95, noon), visitors(2, sent{visitor: "ahead", at: noon, ahead: late}), {{visitor: "c", n: 3, at: noon, ahead: late}}},
			warn, 5, 0, 100, 0.05},
		{"under 5% ahead", [][]sent{onTime(120, noon), visitors(5, sent{visitor: "ahead", at: noon, ahead: late})},
			info, 5, 0, 125, 0.04},
		{"a day of 99 events", [][]sent{visitors(99, sent{visitor: "ahead", at: noon, ahead: late})},
			info, 99, 0, 99, 0},
		{"two visitors' clocks", [][]sent{onTime(80, noon), {{visitor: "a", n: 1, at: noon, ahead: late}, {visitor: "b", n: 19, at: noon, ahead: time.Hour}}},
			info, 20, 0, 100, 0},
		{
			"the day the window starts in", [][]sent{
				visitors(100, sent{visitor: "ahead", at: from, ahead: time.Hour}),
				visitors(100, sent{visitor: "before", at: from.Add(-time.Millisecond), ahead: time.Hour}),
			},
			info, 100, 0, 100, 0,
		},
		{
			"after the window", [][]sent{
				visitors(100, sent{visitor: "ahead", at: now, ahead: time.Hour}),
				onTime(7, now.Add(time.Minute)),
			},
			info, 100, 100, 0, 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			for _, events := range tc.events {
				f.arrive(events...)
			}
			f.insert(testutil.Event{ProjectID: "p_other", Kind: "page_view", OccurTime: noon})
			c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
			d := c.GetClocksAhead()
			if c.GetState() != tc.state || c.GetEventCount() != tc.ahead {
				t.Errorf("state = %v, ahead = %d, want %v, %d", c.GetState(), c.GetEventCount(), tc.state, tc.ahead)
			}
			if d.GetFutureEventCount() != tc.future || d.GetCheckedEventCount() != tc.total {
				t.Errorf("future = %d, checked = %d, want %d, %d", d.GetFutureEventCount(), d.GetCheckedEventCount(), tc.future, tc.total)
			}
			if d.GetWorstDayShare() != tc.share || d.HasWorstDayStartTime() != (tc.share > 0) {
				t.Errorf("worst day = %v at %v, want a share of %v", d.GetWorstDayStartTime().AsTime(), d.GetWorstDayShare(), tc.share)
			}
			if tc.share > 0 && !d.GetWorstDayStartTime().AsTime().Equal(day) {
				t.Errorf("worst day = %v, want %v", d.GetWorstDayStartTime().AsTime(), day)
			}
		})
	}
}

func TestClocksAheadCountsDaysInTheProjectZone(t *testing.T) {
	f := setup(t)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, kolkata)
	// One day in Kolkata, two in UTC: 50 events at 00:10 and 50 at 23:50.
	morning, night := day.Add(10*time.Minute), day.Add(23*time.Hour+50*time.Minute)
	f.arrive(visitors(50, sent{visitor: "morning", at: morning, ahead: time.Hour})...)
	f.arrive(visitors(50, sent{visitor: "night", at: night, ahead: time.Hour})...)
	f.arrive(visitors(4, sent{visitor: "tomorrow", at: now.Add(day24), ahead: day24})...)
	// A day with none ahead, after one with some.
	f.arrive(sent{visitor: "on-time", n: 3, at: day.Add(2 * day24)})

	c := f.check(Project{Timezone: "Asia/Kolkata"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
	d := c.GetClocksAhead()
	if c.GetState() != warn || c.GetEventCount() != 104 {
		t.Errorf("state = %v, ahead = %d, want WARN over the day's 100 and the 4 after the window", c.GetState(), c.GetEventCount())
	}
	seen(t, c, morning, now.Add(day24))
	if got := d.GetWorstDayStartTime().AsTime(); !got.Equal(day) || d.GetWorstDayShare() != 1 {
		t.Errorf("worst day = %v at %v, want %v at 1", got, d.GetWorstDayShare(), day)
	}

	// In UTC the same events make two days of 50, neither judged.
	c = f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
	if c.GetState() != info || c.GetClocksAhead().HasWorstDayStartTime() {
		t.Errorf("UTC: state = %v, worst day = %v, want INFO with no day judged", c.GetState(), c.GetClocksAhead().GetWorstDayStartTime())
	}
}

// A call at the project's midnight has a window that starts at midnight too, so
// it holds its first day whole.
func TestClocksAheadJudgesAWholeFirstDay(t *testing.T) {
	f := setup(t)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 20, 0, 0, 0, 0, kolkata)
	first := now.Add(-30 * day24)
	f.arrive(visitors(100, sent{visitor: "ahead", at: first.Add(time.Hour), ahead: time.Hour})...)

	c := f.check(Project{Timezone: "Asia/Kolkata"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
	if d := c.GetClocksAhead(); c.GetState() != warn || !d.GetWorstDayStartTime().AsTime().Equal(first) {
		t.Errorf("state = %v, worst day = %v, want WARN on %v", c.GetState(), d.GetWorstDayStartTime().AsTime(), first)
	}
}

func TestAProjectZoneThatDoesNotLoadFailsOnlyTheChecksByDay(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	resp, err := f.svc.Check(t.Context(), Project{ID: projectID, CreateTime: now.Add(-60 * day24), Timezone: "Mars/Olympus"}, now)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, c := range resp.GetChecks() {
		want := ok
		if k := c.GetKind(); k == healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD || k == stoppedEvents || k == repeatedPageViews {
			want = unknown
		}
		if c.GetState() != want {
			t.Errorf("%v = %v, want %v", c.GetKind(), c.GetState(), want)
		}
	}
}

func TestBeforeProjectCountsAllTime(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	created := now.Add(-60 * day24)
	site := "https://shop.example.com/"
	f.insert(times(2, page(created.Add(-400*day24), site, "web", ""))...)
	other := page(created.Add(-500*day24), site, "web", "")
	other.ProjectID = "p_other"
	f.insert(
		other,
		page(created.Add(-time.Hour), site, "web", ""),
		page(created, site, "web", ""),
		page(created.Add(time.Hour), site, "web", ""),
		page(now.Add(-day24), site, "web", ""),
	)
	c := f.check(Project{CreateTime: created, Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_BEFORE_PROJECT)
	if c.GetState() != info || c.GetEventCount() != 3 {
		t.Errorf("state = %v, count = %d, want INFO over all time, 3", c.GetState(), c.GetEventCount())
	}
	seen(t, c, created.Add(-400*day24), created.Add(-time.Hour))
}
