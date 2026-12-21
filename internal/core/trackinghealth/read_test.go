package trackinghealth

import (
	"fmt"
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
	ch := testutil.SetupClickHouse(t)
	return &fixture{t: t, svc: NewService(ch.Conn), ch: ch}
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
	if got := c.GetFirstSeenTime().AsTime(); !got.Equal(first) {
		t.Errorf("first seen = %v, want %v", got, first)
	}
	if got := c.GetLastSeenTime().AsTime(); !got.Equal(last) {
		t.Errorf("last seen = %v, want %v", got, last)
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
	}
	if len(resp.GetChecks()) != len(want) {
		t.Fatalf("%d checks, want %d", len(resp.GetChecks()), len(want))
	}
	for i, c := range resp.GetChecks() {
		if c.GetKind() != want[i] || c.GetState() != ok || c.GetEventCount() != 0 || c.HasFirstSeenTime() || c.HasLastSeenTime() {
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

func TestOldBrowserSDKFindsWebEventsWithoutPlatform(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	site := "https://shop.example.com/"
	f.insert(times(3, page(now.Add(-2*day24), site, "", "0.0.2"))...)
	f.insert(
		page(now.Add(-day24), site, "", "0.0.3"),
		page(now.Add(-3*day24), site, "", ""),
		// pug-web 0.0.4 on: it sends $platform.
		page(now.Add(-day24), site, "web", "0.0.5"),
		// A crawler request isn't a browser's.
		testutil.Event{Kind: "crawler_request", Auto: map[string]string{"$url": site}, OccurTime: now.Add(-day24)},
		// An app's event has no web URL.
		testutil.Event{Kind: "app_open", OccurTime: now.Add(-day24)},
		page(now.Add(-40*day24), site, "", "0.0.2"),
		page(now.Add(time.Minute), site, "", "0.0.2"),
	)
	other := page(now.Add(-day24), site, "", "0.0.2")
	other.ProjectID = "p_other"
	f.insert(other)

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
	want := []version{{"0.0.2", 3}, {"", 1}, {"0.0.3", 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("versions = %v, want %v", got, want)
	}
}

func TestOldBrowserSDKReturnsTheVersionsWithTheMostEvents(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for i := range maxRows + 3 {
		events = append(events, times(i+1, page(now.Add(-day24), "https://shop.example.com/", "", fmt.Sprintf("0.0.%d", i)))...)
	}
	f.insert(events...)
	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK)
	if want := int64(len(events)); c.GetEventCount() != want {
		t.Errorf("count = %d, want every version's %d", c.GetEventCount(), want)
	}
	versions := c.GetOldBrowserSdk().GetVersions()
	if len(versions) != maxRows {
		t.Fatalf("%d versions, want %d", len(versions), maxRows)
	}
	if v := versions[0]; v.GetVersion() != fmt.Sprintf("0.0.%d", maxRows+2) || v.GetEventCount() != maxRows+3 {
		t.Errorf("first version = %v, want the one with the most events", v)
	}
}

func TestEmailAddressesCountsPlacesNotValues(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	at := func(d int) time.Time { return now.Add(-time.Duration(d) * day24) }
	custom := func(kind string, d int, props map[string]string) testutil.Event {
		return testutil.Event{Kind: kind, Custom: props, OccurTime: at(d)}
	}
	signup := custom("signup", 1, map[string]string{"email": "Ana@Example.com"})
	signup.Auto = map[string]string{"$url": "https://shop.example.com/u/Cy@Example.com"}
	f.insert(
		signup,
		custom("signup", 2, map[string]string{"email": "ana@example.com"}),
		custom("signup", 3, map[string]string{"email": "bo@example.com"}),
		custom("contact_shown", 4, map[string]string{"contact": "hello@shop.example.com"}),
		custom("contact_shown", 5, map[string]string{"contact": "hello@shop.example.com"}),
		// Not an address on its own.
		custom("feedback", 1, map[string]string{"note": "write to hello@shop.example.com"}),
		custom("click", 6, map[string]string{"text": "hello@shop.example.com", "tag": "a"}),
		// A text property, but not a click's.
		custom("share", 7, map[string]string{"text": "di@example.com"}),
		page(at(8), "https://shop.example.com/signup?email=cy%40example.com", "web", ""),
		page(at(9), "https://shop.example.com/u/Cy@Example.com", "web", ""),
		page(at(1), "https://shop.example.com/pricing", "web", ""),
		custom("signup", 40, map[string]string{"email": "old@example.com"}),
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
	type place struct {
		kind              healthv1.EmailAddressPlaceKind
		name              string
		events, addresses int64
	}
	var got []place
	for _, p := range c.GetEmailAddresses().GetPlaces() {
		got = append(got, place{p.GetKind(), p.GetName(), p.GetEventCount(), p.GetAddressCount()})
	}
	property := healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY
	want := []place{
		{property, "email", 3, 2},
		{healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_URL, "", 3, 1},
		{property, "contact", 2, 1},
		{healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_CLICK_TEXT, "", 1, 1},
		{property, "text", 1, 1},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("places = %v,\nwant %v", got, want)
	}
}

func TestEmailAddressesJudgesEveryPlace(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for i := range maxRows {
		events = append(events, times(3, testutil.Event{
			Kind:      "contact_shown",
			Custom:    map[string]string{fmt.Sprintf("p%02d", i): "hello@shop.example.com"},
			OccurTime: now.Add(-day24),
		})...)
	}
	f.insert(events...)
	c := f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if c.GetState() != info {
		t.Errorf("one address a place: state = %v, want INFO", c.GetState())
	}

	// Past the places returned, a property with two people's addresses.
	f.insert(
		testutil.Event{Kind: "signup", Custom: map[string]string{"zz": "ana@example.com"}, OccurTime: now.Add(-day24)},
		testutil.Event{Kind: "signup", Custom: map[string]string{"zz": "bo@example.com"}, OccurTime: now.Add(-day24)},
	)
	c = f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES)
	if c.GetState() != warn {
		t.Errorf("state = %v, want WARN from a place past the %d returned", c.GetState(), maxRows)
	}
	places := c.GetEmailAddresses().GetPlaces()
	if len(places) != maxRows {
		t.Fatalf("%d places, want %d", len(places), maxRows)
	}
	for _, p := range places {
		if p.GetName() == "zz" {
			t.Errorf("places hold zz, want the %d with the most events", maxRows)
		}
	}
	if c.GetEventCount() != 3*maxRows+2 {
		t.Errorf("count = %d, want every place's %d", c.GetEventCount(), 3*maxRows+2)
	}
}

func TestClocksAheadCountsDaysInTheProjectZone(t *testing.T) {
	f := setup(t)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	// Events dated after the wall clock are ahead of their arrival, so the
	// window ends days after it.
	wall := time.Now().UTC().Truncate(time.Second)
	now := wall.Add(3 * day24)
	l := wall.Add(2 * day24).In(kolkata)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, kolkata)
	// One day in Kolkata, two in UTC: 50 events at 00:10 and 50 at 23:50.
	f.insert(times(50, page(day.Add(10*time.Minute), "https://shop.example.com/", "web", ""))...)
	f.insert(times(50, page(day.Add(23*time.Hour+50*time.Minute), "https://shop.example.com/", "web", ""))...)
	f.insert(times(120, page(wall.Add(-10*day24), "https://shop.example.com/", "web", ""))...)
	// Under 5 minutes ahead.
	f.insert(times(5, page(wall.Add(2*time.Minute), "https://shop.example.com/", "web", ""))...)
	// After the window.
	f.insert(times(4, page(now.Add(day24), "https://shop.example.com/", "web", ""))...)

	c := f.check(Project{Timezone: "Asia/Kolkata"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
	if c.GetState() != warn {
		t.Errorf("state = %v, want WARN: a Kolkata day of 100 events all ahead", c.GetState())
	}
	if c.GetEventCount() != 104 {
		t.Errorf("ahead = %d, want the day's 100 and the 4 after the window", c.GetEventCount())
	}
	seen(t, c, day.Add(10*time.Minute), now.Add(day24))
	d := c.GetClocksAhead()
	if d.GetCheckedEventCount() != 225 || d.GetFutureEventCount() != 4 {
		t.Errorf("checked = %d, future = %d, want 225 and 4", d.GetCheckedEventCount(), d.GetFutureEventCount())
	}
	if got := d.GetWorstDayStartTime().AsTime(); !got.Equal(day) || d.GetWorstDayShare() != 1 {
		t.Errorf("worst day = %v at %v, want %v at 1", got, d.GetWorstDayShare(), day)
	}

	// In UTC the same events make two days of 50, neither judged.
	c = f.check(Project{Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_CLOCKS_AHEAD)
	if c.GetState() != info || c.GetClocksAhead().HasWorstDayStartTime() {
		t.Errorf("UTC: state = %v, worst day = %v, want INFO with no day judged", c.GetState(), c.GetClocksAhead().GetWorstDayStartTime())
	}
}

func TestBeforeProjectCountsAllTime(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	created := now.Add(-60 * day24)
	site := "https://shop.example.com/"
	f.insert(times(2, page(created.Add(-400*day24), site, "web", ""))...)
	f.insert(
		page(created.Add(-time.Hour), site, "web", ""),
		page(created.Add(time.Hour), site, "web", ""),
		page(now.Add(-day24), site, "web", ""),
	)
	c := f.check(Project{CreateTime: created, Timezone: "UTC"}, now, healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_BEFORE_PROJECT)
	if c.GetState() != info || c.GetEventCount() != 3 {
		t.Errorf("state = %v, count = %d, want INFO over all time, 3", c.GetState(), c.GetEventCount())
	}
	seen(t, c, created.Add(-400*day24), created.Add(-time.Hour))
}
