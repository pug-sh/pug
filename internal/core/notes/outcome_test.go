package notes

import (
	"fmt"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/testutil"
)

// act gives an event of kind by visitor on example.com at t, on the page path
// unless it is "", with custom properties custom.
func act(project, visitor, kind string, t time.Time, path string, custom map[string]string) testutil.Event {
	auto := map[string]string{
		autoprop.PropPlatform:    "web",
		attribution.PropHostname: "example.com",
	}
	if path != "" {
		auto[attribution.PropPathname] = path
	}
	return testutil.Event{
		EventID:    uuid.NewString(),
		ProjectID:  project,
		DistinctID: visitor,
		Kind:       kind,
		SessionID:  uuid.NewString(),
		Auto:       auto,
		Custom:     custom,
		OccurTime:  t,
	}
}

// click is visitor clicking an element whose text is text at t.
func click(project, visitor string, t time.Time, text string) testutil.Event {
	return act(project, visitor, "click", t, "/", map[string]string{"text": text})
}

// surgeVisitor is the ith of onDay's n visitors from referrer on March d, and
// the time of their page view.
func surgeVisitor(i, n, d int, referrer string) (string, time.Time) {
	return fmt.Sprintf("%d-%s-%d", d, referrer, i), at(d, 8, 0).Add(12 * time.Hour * time.Duration(i) / time.Duration(n))
}

// usualVisitors gives a project 100 visitors with no referrer over March 1
// and 2, the first stepped of whom click "Start free" 10 minutes after their
// page view. With quiet's, the 28 days before a note that starts on March 4
// hold 128 visitors.
func usualVisitors(project string, stepped int) []testutil.Event {
	events := visits(project, "usual", 100, at(1, 0, 0), 48*time.Hour, "")
	for i := range stepped {
		events = append(events, click(project, events[i].DistinctID, events[i].OccurTime.Add(10*time.Minute), "Start free"))
	}
	return events
}

// identify leaves in ClickHouse what identify() does: a profile of the external
// id, with the anonymous one as its alias.
func (f *fixture) identify(t *testing.T, project, anonymous, external string) {
	t.Helper()
	profile := "profile-" + external
	if err := f.ch.Conn.Exec(t.Context(), "insert into profiles (project_id, id, external_id, properties) values (?, ?, ?, '{}')",
		project, profile, external); err != nil {
		t.Fatal(err)
	}
	if err := f.ch.Conn.Exec(t.Context(), "insert into profile_aliases (project_id, profile_id, alias_id) values (?, ?, ?)",
		project, profile, anonymous); err != nil {
		t.Fatal(err)
	}
}

func TestContactLink(t *testing.T) {
	re := regexp.MustCompile(contactLink)
	for href, want := range map[string]bool{
		"tel:redacted":           true,
		"sms:redacted":           true,
		"mailto:redacted":        true,
		"whatsapp:redacted":      true,
		"https://wa.me/redacted": true,
		"https://api.whatsapp.com/send?phone=redacted": true,
		"https://web.whatsapp.com/send?phone=redacted": true,
		"https://calendly.com/example/intro":           true,
		"https://cal.com/example":                      true,

		"":                              false,
		"mailto:":                       false,
		"sms:":                          false,
		"whatsapp:":                     false,
		"https://wa.me/":                false,
		"https://api.whatsapp.com/send": false,
		"https://local.com/example":     false,
		"https://example.com/tel:1":     false,
	} {
		if got := re.MatchString(href); got != want {
			t.Errorf("%q counts = %t, want %t", href, got, want)
		}
	}
}

func TestSourceNoteCountsNextSteps(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 50, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	var steps []testutil.Event
	for i, step := range []func(visitor string, arrived time.Time) []testutil.Event{
		func(v string, a time.Time) []testutil.Event { // counts
			return []testutil.Event{click(p, v, a.Add(10*time.Minute), "Start free")}
		},
		func(v string, a time.Time) []testutil.Event { // not a call to action
			return []testutil.Event{click(p, v, a.Add(10*time.Minute), "Read more")}
		},
		func(v string, a time.Time) []testutil.Event { // counts
			return []testutil.Event{act(p, v, "form_submit", a.Add(5*time.Minute), "/contact", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // a sign-in form
			return []testutil.Event{act(p, v, "form_submit", a.Add(5*time.Minute), "/signin", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // counts: the catalog's signup
			return []testutil.Event{act(p, v, "signup", a.Add(time.Minute), "", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // the site's own, only looking
			return []testutil.Event{act(p, v, "quote_hovered", a.Add(time.Minute), "", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // counts: the site's own conversion
			return []testutil.Event{act(p, v, "tour_booked", a.Add(time.Minute), "", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // a paragraph, not a button
			return []testutil.Event{click(p, v, a.Add(time.Minute), "Start reading our long guide to everything here")}
		},
		func(v string, a time.Time) []testutil.Event { // a bot's
			return tagged([]testutil.Event{click(p, v, a.Add(time.Minute), "Start free")}, autoprop.PropBot, "true")
		},
		func(v string, a time.Time) []testutil.Event { // before the visitor arrived
			return []testutil.Event{click(p, v, a.Add(-time.Hour), "Pricing")}
		},
		func(v string, a time.Time) []testutil.Event { // the catalog's, read as a conversion by name only
			return []testutil.Event{act(p, v, "subscription_canceled", a.Add(time.Minute), "", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // counts: the catalog's purchase
			return []testutil.Event{act(p, v, "purchase", a.Add(time.Minute), "", nil)}
		},
		func(v string, a time.Time) []testutil.Event { // a search box
			return []testutil.Event{act(p, v, "form_submit", a.Add(time.Minute), "/", map[string]string{"action": "/api/search/"})}
		},
		func(v string, a time.Time) []testutil.Event { // counts: a phone number
			return []testutil.Event{act(p, v, "click", a.Add(time.Minute), "/", map[string]string{"text": "+1 555 0100", "href": "tel:redacted"})}
		},
		func(v string, a time.Time) []testutil.Event { // counts: an icon that opens a chat
			return []testutil.Event{act(p, v, "click", a.Add(time.Minute), "/", map[string]string{"href": "https://wa.me/redacted"})}
		},
		func(v string, a time.Time) []testutil.Event { // shares the page by email
			return []testutil.Event{act(p, v, "click", a.Add(time.Minute), "/", map[string]string{"text": "Email this", "href": "mailto:"})}
		},
	} {
		steps = append(steps, step(surgeVisitor(i, n, 4, referrer))...)
	}
	f.insert(t, steps...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	o := got[0].details.GetOutcome()
	if o.GetVisitorCount() != n || o.GetNextStepVisitorCount() != 7 ||
		o.GetUsualVisitorCount() != 128 || o.GetUsualNextStepVisitorCount() != 10 {
		t.Errorf("outcome = %v, want 7 of 50 visitors, against 10 of 128", o)
	}
	want := "50 visitors from news.example.com on Mar 4, usually none. " +
		"7 of them (14%) took a next step within a day, against a usual 8%."
	if got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

func TestNextStepsCountWithinADay(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 3, referrer)...)
	f.insert(t, onDay(p, n, 4, referrer)...)
	late, arrived := surgeVisitor(0, n, 3, referrer)
	inTime, arrivedToo := surgeVisitor(1, n, 3, referrer)
	f.insert(t,
		click(p, late, arrived.Add(25*time.Hour), "Start free"),
		click(p, inTime, arrivedToo.Add(23*time.Hour), "Start free"),
	)

	sourcePass(t, f.on(), at(3, 20, 5))
	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if o := got[0].details.GetOutcome(); o.GetVisitorCount() != 2*n || o.GetNextStepVisitorCount() != 1 {
		t.Errorf("outcome = %v, want 1 of 40 visitors: a step 25 hours after arriving is too late", o)
	}
}

// The SDK sends an anonymous id until the site calls identify(), then the site's
// own, so a visitor who signs up takes their later steps under another id.
func TestStepsAfterIdentifyCount(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	usual := usualVisitors(p, 10)
	f.insert(t, usual...)
	f.identify(t, p, usual[50].DistinctID, "customer")
	f.insert(t, act(p, "customer", "purchase", usual[50].OccurTime.Add(time.Hour), "", nil))

	const n, referrer = 20, "news.example.com"
	surge := visits(p, "anon", n, at(4, 8, 0), 12*time.Hour, referrer)
	f.insert(t, surge...)
	for i, e := range surge[:8] {
		user := fmt.Sprintf("user-%d", i)
		f.identify(t, p, e.DistinctID, user)
		f.insert(t, act(p, user, "purchase", e.OccurTime.Add(10*time.Minute), "", nil))
	}
	// A step from before the visitor came from the referrer is not one either.
	f.identify(t, p, surge[8].DistinctID, "user-8")
	f.insert(t, act(p, "user-8", "purchase", surge[8].OccurTime.Add(-time.Hour), "", nil))

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	o := got[0].details.GetOutcome()
	if o.GetVisitorCount() != n || o.GetNextStepVisitorCount() != 8 {
		t.Errorf("outcome = %v, want 8 of 20 visitors, those who bought once identified", o)
	}
	if o.GetUsualVisitorCount() != 128 || o.GetUsualNextStepVisitorCount() != 11 {
		t.Errorf("usual = %d of %d, want 11 of 128: 10 who clicked, and one who bought once identified",
			o.GetUsualNextStepVisitorCount(), o.GetUsualVisitorCount())
	}
}

// The next day's first pass takes a day's last visitors into its note, with a
// step one of them took after midnight.
func TestStepAfterMidnightCountsForTheDayBefore(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const referrer = "news.example.com"
	f.insert(t, visits(p, "evening", 20, at(4, 22, 0), 110*time.Minute, referrer)...)
	svc := f.on()
	sourcePass(t, svc, at(4, 23, 55))

	last := visits(p, "last", 2, at(4, 23, 56), 2*time.Minute, referrer)
	f.insert(t, append(last, click(p, last[0].DistinctID, at(5, 0, 2), "Start free"))...)
	if res := sourcePass(t, svc, at(5, 0, 5)); res.Extended != 1 {
		t.Errorf("the next day's first pass: result = %+v, want 1 extended", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if o := got[0].details.GetOutcome(); o.GetVisitorCount() != 22 || o.GetNextStepVisitorCount() != 1 {
		t.Errorf("outcome = %v, want 1 of 22 visitors: the step came after midnight, minutes after arriving", o)
	}
}

// A visitor may take their step hours after the note's last one came, when nothing else about the note changes.
func TestNoteCountsAStepTakenLate(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)

	first, _ := surgeVisitor(0, n, 4, referrer) // came at 8:00
	f.insert(t, act(p, first, "purchase", at(5, 7, 30), "", nil))
	if res := sourcePass(t, svc, at(5, 7, 35)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("the pass after the step: result = %+v, want 1 extended", res)
	}
	if res := sourcePass(t, svc, at(5, 7, 40)); res.Extended != 0 || res.Written != 0 {
		t.Errorf("the pass after that: result = %+v, want nothing written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	want := "20 visitors from news.example.com on Mar 4, usually none. " +
		"1 of them (5%) took a next step within a day, against a usual 8%."
	if got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

func TestOutcomeKeepsTheUsualCountsOfItsStart(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	sourcePass(t, f.on(), sourceNow)

	// Had the pass counted the usual visitors again, these would be among them.
	more := visits(p, "more", 50, at(2, 0, 0), 12*time.Hour, "")
	for _, e := range slices.Clone(more) {
		more = append(more, click(p, e.DistinctID, e.OccurTime.Add(time.Minute), "Start free"))
	}
	f.insert(t, more...)
	f.insert(t, onDay(p, n, 5, referrer)...)
	for i := range 4 {
		v, arrived := surgeVisitor(i, n, 5, referrer)
		f.insert(t, click(p, v, arrived.Add(time.Minute), "Book now"))
	}
	sourcePass(t, f.on(), at(5, 20, 5))

	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	o := got[0].details.GetOutcome()
	if o.GetUsualVisitorCount() != 128 || o.GetUsualNextStepVisitorCount() != 10 {
		t.Errorf("usual = %d of %d, want 10 of 128, as counted when the note started",
			o.GetUsualNextStepVisitorCount(), o.GetUsualVisitorCount())
	}
	if o.GetVisitorCount() != 2*n || o.GetNextStepVisitorCount() != 4 {
		t.Errorf("outcome = %v, want 4 of 40 visitors", o)
	}
}

func TestNoteWrittenBeforeOutcomesGetsOneFromItsStart(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	sourcePass(t, f.on(), sourceNow)
	if _, err := f.pg.Exec(t.Context(),
		"update annotations set details = details - 'outcome' where project_id = $1", p); err != nil {
		t.Fatal(err)
	}

	f.insert(t, onDay(p, n, 5, referrer)...)
	sourcePass(t, f.on(), at(5, 20, 5))
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if o := got[0].details.GetOutcome(); o.GetUsualVisitorCount() != 128 || o.GetUsualNextStepVisitorCount() != 10 {
		t.Errorf("outcome = %v, want the usual counts of the 28 days before the note's start: 10 of 128", o)
	}
}

func TestNoNextStepAnywhereAddsNoSentence(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if want := "20 visitors from news.example.com on Mar 4, usually none."; got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
	if o := got[0].details.GetOutcome(); o.GetVisitorCount() != 20 || o.GetNextStepVisitorCount() != 0 ||
		o.GetUsualVisitorCount() != 28 || o.GetUsualNextStepVisitorCount() != 0 {
		t.Errorf("outcome = %v, want 0 of 20 visitors, against 0 of 28", o)
	}
}

func TestStepKindsAreInTheCatalog(t *testing.T) {
	if _, found := slices.BinarySearch(catalogKinds, "page_view"); !found {
		t.Fatalf("catalog = %v, want pug's event catalog, page_view among it", catalogKinds)
	}
	for _, kind := range stepKinds {
		if _, found := slices.BinarySearch(catalogKinds, kind); !found {
			t.Errorf("step kind %s is not in pug's event catalog", kind)
		}
	}
}
