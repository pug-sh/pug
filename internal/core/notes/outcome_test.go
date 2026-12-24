package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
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
		"https://whatsapp.com/send?phone=redacted":     true,
		"https://www.whatsapp.com/send?phone=redacted": true,
		"https://api.whatsapp.com/redacted":            true,
		"https://calendly.com/example/intro":           true,
		"https://cal.com/example":                      true,
		"https://t.me/redacted":                        true,
		"https://telegram.me/redacted":                 true,
		"https://telegram.dog/redacted":                true,
		"tg:redacted":                                  true,
		"facetime:redacted":                            true,
		"skype:redacted":                               true,
		"callto:redacted":                              true,

		"":                                   false,
		"mailto:":                            false,
		"sms:":                               false,
		"whatsapp:":                          false,
		"https://wa.me/":                     false,
		"https://api.whatsapp.com/send":      false,
		"https://chat.whatsapp.com/redacted": false,
		"https://www.whatsapp.com/redacted":  false,
		"https://whatsapp.com/channel/0029":  false,
		"https://t.me/example_news":          false,
		"https://local.com/example":          false,
		"https://example.com/tel:1":          false,
	} {
		if got := re.MatchString(href); got != want {
			t.Errorf("%q counts = %t, want %t", href, got, want)
		}
	}
}

// The forms the browser SDK sends for a link that only shares the page, and those
// of links that don't.
func TestShareLink(t *testing.T) {
	re := regexp.MustCompile(shareLink)
	for href, want := range map[string]bool{
		"mailto:":                        true,
		"sms:":                           true,
		"whatsapp:":                      true,
		"https://wa.me/":                 true,
		"https://api.whatsapp.com/send":  true,
		"https://api.whatsapp.com/send/": true,
		"https://web.whatsapp.com/send":  true,
		"https://whatsapp.com/send":      true,

		"":                       false,
		"mailto:redacted":        false,
		"https://wa.me/redacted": false,
		"https://api.whatsapp.com/send?phone=redacted": false,
		"https://whatsapp.com/channel/0029":            false,
		"https://example.com/send":                     false,
	} {
		if got := re.MatchString(href); got != want {
			t.Errorf("%q shares the page = %t, want %t", href, got, want)
		}
	}
}

// Every event here is on one project, and the rule picks the next steps among
// them in ClickHouse, as a pass does.
func TestNextStepRule(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	type stepCase struct {
		name string
		e    testutil.Event
		want bool
	}
	var cases []stepCase
	add := func(name string, want bool, kind, path string, custom map[string]string) {
		cases = append(cases, stepCase{name, act(p, "visitor", kind, at(4, 8, 0), path, custom), want})
	}
	for kind, want := range map[string]bool{
		// The site's own events: a whole word reads as a conversion, however the
		// name joins its words.
		"tour_booked":           true,
		"tourBooked":            true,
		"tour-booked":           true,
		"tour.booked":           true,
		"interview_booked":      true,
		"booking_flow_started":  true,
		"user_signed_up":        true,
		"free_signup":           true,
		"signUpCompleted":       true,
		"sign-up":               true,
		"account_registered":    true,
		"registration_done":     true,
		"newsletter_subscribed": true,
		"demo2_requested":       true,
		"order_placed":          true,
		"preorder_placed":       true,
		"check_out_started":     true,
		"contact_click":         true,
		"lead_created":          true,
		"quote_requested":       true,
		"download":              true,
		"plugin_installed":      true,
		"waitlist_joined":       true,

		// A part of another word doesn't.
		"bookmark_added":         false,
		"facebook_share":         false,
		"leaderboard_opened":     false,
		"misleading_flag":        false,
		"border_changed":         false,
		"recorder_started":       false,
		"industrial_tab":         false,
		"demographics_set":       false,
		"installment_picked":     false,
		"joint_article_opened":   false,
		"registry_token_created": false,
		"sign_uploaded":          false,

		// Nor does one that was only looked at.
		"quote_hovered":         false,
		"demo_viewed":           false,
		"order_preview_opened":  false,
		"order_overview_opened": false,
		"checkoutPageview":      false,
		"signup_form_seen":      false,
		"trial_impression":      false,
		"contact_dialog_shown":  false,

		// Nor one that failed, was called off or was undone.
		"signup_failed":           false,
		"signup_error":            false,
		"signupInvalidEmail":      false,
		"checkout_abandoned":      false,
		"booking_cancelled":       false,
		"order_canceled":          false,
		"order_refunded_by_staff": false,
		"purchase_declined":       false,
		"quote_rejected":          false,
		"install_blocked":         false,
		"download_denied":         false,
		"trial_expired":           false,
		"trial_ended":             false,
		"lead_deleted":            false,
		"contact_removed":         false,
		"signup_skipped":          false,
		"signup_banner_dismissed": false,
		"contact_dialog_closed":   false,
		"unsubscribed":            false,
		"newsletter_unsubscribed": false,
		"app_uninstalled":         false,

		// Nor a list's controls.
		"apply_filter":       false,
		"sort_order_changed": false,

		// The catalog's count when stepKinds has them, whatever their names.
		"signup":                true,
		"trial_converted":       true,
		"subscription_canceled": false,
		"payment_failed":        false,
		"order_refunded":        false,
	} {
		add("event "+kind, want, kind, "", nil)
	}
	for text, want := range map[string]bool{
		"Start free":                      true,
		"Book now":                        true,
		"Sign up":                         true,
		"Sign-up":                         true,
		"Signup":                          true,
		"Pricing":                         true,
		strings.Repeat("x", 35) + " book": true,  // 40 characters
		strings.Repeat("x", 36) + " book": false, // 41
		"Read more":                       false,
		"Bookmark":                        false,
		"":                                false,
	} {
		add(fmt.Sprintf("click %q", text), want, "click", "/", map[string]string{"text": text})
	}
	for _, click := range []struct {
		text, href string
		want       bool
	}{
		{"Book now", "https://example.com/book", true},
		{"WhatsApp", "https://wa.me/redacted", true},
		{"", "https://wa.me/redacted", true},
		// An older browser SDK sends no href.
		{"WhatsApp", "", true},
		{"Join our share market course", "", true},
		{"Share your needs on WhatsApp", "", true},

		{"Share on WhatsApp", "", false},
		{"Click to share on WhatsApp", "", false},
		{"Share this quote", "https://example.com/quotes/7", false},
		{"WhatsApp", "https://wa.me/", false},
		{"WhatsApp", "https://api.whatsapp.com/send", false},
		{"Email this quote", "mailto:", false},
	} {
		add(fmt.Sprintf("click %q to %q", click.text, click.href), click.want, "click", "/", map[string]string{"text": click.text, "href": click.href})
	}
	for _, form := range []struct {
		path, action string
		want         bool
	}{
		{"/contact", "", true},
		{"/contact", "https://example.com/contact", true},
		{"/signup", "https://example.com/signup", true},
		{"/blog/introducing-acme", "https://example.com/newsletter", true},
		{"/blog/integrations", "", true},
		{"/design/interior", "", true},
		{"/blog/designing-a-logo", "", true},
		{"/authors/jane", "", true},
		{"/authentic-leather", "", true},
		{"/research/contact", "", true},
		// The site's own hostname says nothing about the form.
		{"/contact", "https://www.acme-search.com/contact", true},
		{"/contact", "https://blog.internal.example.com/contact", true},

		{"/signin", "", false},
		{"/sign-in", "", false},
		{"/account/login", "", false},
		{"/log_in", "", false},
		{"/wp-login.php", "", false},
		{"/", "https://example.com/LoginForm", false},
		{"/", "https://example.com/userlogin.php", false},
		{"/", "https://example.com/logout", false},
		{"/", "https://example.com/users/sign_out", false},
		{"/auth/callback", "", false},
		{"/", "https://example.com/oauth2/start", false},
		{"/", "https://example.com/authorize", false},
		{"/authenticate", "", false},
		{"/users/password/new", "", false},
		{"/forgotpassword", "", false},
		{"/search", "", false},
		{"/jobsearch", "", false},
		{"/", "/api/search/", false},
		{"/", "https://www.example.com/site-search", false},
	} {
		add("form on "+form.path+" to "+form.action, form.want, "form_submit", form.path, map[string]string{"action": form.action})
	}

	events := make([]testutil.Event, len(cases))
	for i, c := range cases {
		events[i] = c.e
	}
	f.insert(t, events...)
	query, args, err := chq.NewQuery().
		Select("toString(e.event_id)").
		From("events e").
		Where(chq.Eq("e.project_id", p), nextStep()).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.ch.Conn.Query(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	steps := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		steps[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := steps[c.e.EventID]; got != c.want {
			t.Errorf("%s: a next step = %t, want %t", c.name, got, c.want)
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
	// Bots are among neither the note's visitors nor the usual ones.
	bots := append(visits(p, "bot", 5, at(4, 9, 0), time.Hour, referrer), visits(p, "usual-bot", 5, at(1, 9, 0), time.Hour, "")...)
	f.insert(t, tagged(bots, autoprop.PropBot, "true")...)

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
		"7 of them (14%) have taken a next step so far; usually 8% do within a day."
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
	want := "20 visitors from news.example.com on Mar 4, usually none. " +
		"8 of them (40%) have taken a next step so far, well over the usual 9%."
	if got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

// A step counts for the arrivals it follows within a day, not for every arrival
// of its person: one with two ids took a step before the first's arrival, one
// after it, and none from the second's until more than a day later.
func TestStepCountsForTheArrivalsItFollows(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 40, "news.example.com"
	f.insert(t, onDay(p, n, 3, referrer)...)
	f.insert(t, onDay(p, n, 4, referrer)...)
	first, arrived := surgeVisitor(n/10, n, 3, referrer)
	second, arrivedLater := surgeVisitor(n/2, n, 3, referrer)
	f.identify(t, p, first, "customer")
	f.identify(t, p, second, "customer")
	f.insert(t,
		act(p, "customer", "purchase", arrived.Add(-time.Hour), "", nil),
		act(p, "customer", "purchase", arrived.Add(time.Hour), "", nil),
		act(p, "customer", "purchase", arrivedLater.Add(25*time.Hour), "", nil),
	)

	sourcePass(t, f.on(), at(3, 20, 5))
	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if o := got[0].details.GetOutcome(); o.GetVisitorCount() != 2*n || o.GetNextStepVisitorCount() != 1 {
		t.Errorf("outcome = %v, want 1 of 80 visitors: only the first id's arrival had a step within a day", o)
	}
}

// A pass writes a note minutes after its visitors came, with most of their steps
// still to come, and later passes write it again only for what changed.
func TestOutcomeIsSoFarUntilTheVisitorsDayIsOver(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 20)...)
	const n, referrer = 40, "news.example.com"
	surge := visits(p, "new", n, at(4, 12, 0), 9*time.Minute, referrer)
	f.insert(t, surge...)

	svc := f.on()
	check := func(now time.Time, wrote Result, comparison annotationsv1.UsualComparison, outcome string) {
		t.Helper()
		wrote.Candidates = 1
		if res := sourcePass(t, svc, now); res != wrote {
			t.Errorf("the pass at %s: result = %+v, want %+v", now, res, wrote)
		}
		got := f.sourceNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("the pass at %s: %d notes, want 1", now, len(got))
		}
		if want := "40 visitors from news.example.com on Mar 4, usually none. " + outcome; got[0].text != want {
			t.Errorf("the pass at %s: text = %q, want %q", now, got[0].text, want)
		}
		if c := got[0].details.GetOutcome().GetUsualComparison(); c != comparison {
			t.Errorf("the pass at %s: comparison = %v, want %v", now, c, comparison)
		}
	}
	const pending = annotationsv1.UsualComparison_USUAL_COMPARISON_PENDING
	none := "None of them has taken a next step so far; usually 16% do within a day."
	check(at(4, 12, 10), Result{Written: 1}, pending, none)
	check(at(4, 12, 45), Result{Extended: 1}, pending, none) // the note's end moves to the end of the half hour
	check(at(4, 12, 50), Result{}, pending, none)

	for _, e := range surge[:6] {
		f.insert(t, click(p, e.DistinctID, e.OccurTime.Add(3*time.Hour), "Start free"))
	}
	six := "6 of them (15%) have taken a next step so far; usually 16% do within a day."
	check(at(4, 15, 15), Result{Extended: 1}, pending, six)
	check(at(5, 9, 55), Result{}, pending, six)
	const unclear = annotationsv1.UsualComparison_USUAL_COMPARISON_NO_CLEAR_DIFFERENCE
	check(at(5, 23, 50), Result{Extended: 1}, unclear, "6 of them (15%) took a next step within a day, against a usual 16%.")
	check(at(5, 23, 55), Result{}, unclear, "6 of them (15%) took a next step within a day, against a usual 16%.")
}

// The last pass that judges a day runs minutes before the next one ends, so its
// last visitors have had less than a day, and an hour less when clocks go forward.
func TestLastPassLeavesNoOutcomeOpen(t *testing.T) {
	for _, c := range []struct {
		name, zone  string
		day         time.Time // the start of the note's day
		first, last time.Time // the first pass after it, and the last that judges it
	}{
		{"a day of 24 hours follows", "", at(4, 0, 0), at(5, 0, 5), at(5, 23, 55)},
		{"a day of 23 hours follows", "America/New_York", at(7, 5, 0), at(8, 5, 5), at(9, 3, 55)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.sourceProject(t, c.zone)
			f.insert(t, usualVisitors(p, 10)...)
			const referrer = "news.example.com"
			f.insert(t, visits(p, "new", 20, c.day.Add(12*time.Hour), 11*time.Hour, referrer)...)
			f.insert(t, visits(p, "last", 1, c.day.Add(24*time.Hour-2*time.Minute), time.Minute, referrer)...)

			svc := f.on()
			for _, pass := range []struct {
				at   time.Time
				open bool
			}{{c.first, true}, {c.last, false}} {
				sourcePass(t, svc, pass.at)
				got := f.sourceNotes(t, p)
				if len(got) != 1 {
					t.Fatalf("the pass at %s: %d notes, want 1", pass.at, len(got))
				}
				if n := got[0].details.GetOutcome().GetPendingVisitorCount(); (n > 0) != pass.open {
					t.Errorf("the pass at %s: %d visitors pending, want some = %t", pass.at, n, pass.open)
				}
				if soFar := strings.Contains(got[0].text, "so far"); soFar != pass.open {
					t.Errorf("the pass at %s: text = %q, want \"so far\" in it = %t", pass.at, got[0].text, pass.open)
				}
			}
		})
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
		"1 of them (5%) has taken a next step so far; usually 8% do within a day."
	if got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

// From a surge's second day a pass judges both of its days, and leaves the steps taken since the last pass for the second.
func TestRunningNoteCountsNextStepsOnceAPass(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)
	f.insert(t, visits(p, "early", n, at(5, 9, 0), 4*time.Minute, referrer)...)
	sourcePass(t, svc, at(5, 9, 5))

	last, _ := surgeVisitor(n-1, n, 4, referrer) // came at 19:24
	f.insert(t, act(p, last, "purchase", at(5, 9, 6), "", nil))
	f.insert(t, visits(p, "late", n, at(5, 9, 6), 3*time.Minute, referrer)...)
	if res := sourcePass(t, svc, at(5, 9, 10)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("a step and more visitors: result = %+v, want 1 extended", res)
	}
	before, _ := surgeVisitor(n-2, n, 4, referrer) // came at 18:48
	f.insert(t, act(p, before, "purchase", at(5, 9, 11), "", nil))
	if res := sourcePass(t, svc, at(5, 9, 15)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("a step alone: result = %+v, want 1 extended", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if o := got[0].details.GetOutcome(); o.GetVisitorCount() != 3*n || o.GetNextStepVisitorCount() != 2 {
		t.Errorf("outcome = %v, want 2 of 60 visitors", o)
	}
}

// passWithoutSteps runs svc's pass at now with its reads of next steps failing. Only those join the profiles, so they
// alone fail on a project with too many of them, or here with no table of them.
func (f *fixture) passWithoutSteps(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	rename := func(from, to string) {
		t.Helper()
		if err := f.ch.Conn.Exec(t.Context(), "rename table "+from+" to "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("profiles", "profiles_away")
	res, err := svc.Pass(t.Context(), now)
	rename("profiles_away", "profiles")
	if err == nil {
		t.Errorf("the pass at %s reports no failed read", now)
	}
	return res["traffic_source"]
}

// A note is worth having without the sentence about its visitors' next steps.
func TestFailedNextStepsReadCostsOnlyItsSentence(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)
	const (
		headline = "20 visitors from news.example.com on Mar 4, usually none."
		sentence = " None of them has taken a next step so far; usually 8% do within a day."
	)
	svc := f.on()
	for i, step := range []struct {
		name    string
		pass    func(*testing.T, *Service, time.Time) Result
		written int
		text    string
	}{
		{"a new note", f.passWithoutSteps, 1, headline},
		{"the read works again", sourcePass, 1, headline + sentence},
		{"nothing new", f.passWithoutSteps, 0, headline + sentence},
	} {
		if r := step.pass(t, svc, sourceNow.Add(time.Duration(i)*passEvery)); r.Written+r.Extended != step.written {
			t.Errorf("%s: result = %+v, want %d notes written", step.name, r, step.written)
		}
		got := f.sourceNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%s: %d notes, want 1", step.name, len(got))
		}
		if got[0].text != step.text {
			t.Errorf("%s: text = %q, want %q", step.name, got[0].text, step.text)
		}
	}
}

// Where nobody takes a next step, a note says nothing of them and its text never changes. A pass still writes its first
// counts, or every later pass would count the usual visitors again. It writes the last ones too, once none of its
// visitors has time left to take a step, or the note would hold them as pending for good.
func TestCountsThatSayNothingAreStored(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	const n = 20
	f.insert(t, onDay(p, n, 4, "news.example.com")...)

	svc := f.on()
	for _, pass := range []struct {
		name    string
		run     func(*testing.T, *Service, time.Time) Result
		at      time.Time
		wrote   Result
		counted bool
		pending int64
	}{
		{"the read fails", f.passWithoutSteps, sourceNow, Result{Written: 1}, false, 0},
		{"it works", sourcePass, sourceNow.Add(passEvery), Result{Extended: 1}, true, n},
		{"half have run out of time", sourcePass, at(5, 12, 0), Result{}, true, n},
		{"all have", sourcePass, at(5, 23, 50), Result{Extended: 1}, true, 0},
		{"nothing new", sourcePass, at(5, 23, 55), Result{}, true, 0},
	} {
		pass.wrote.Candidates = 1
		if res := pass.run(t, svc, pass.at); res != pass.wrote {
			t.Errorf("%s: result = %+v, want %+v", pass.name, res, pass.wrote)
		}
		got := f.sourceNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%s: %d notes, want 1", pass.name, len(got))
		}
		if o := got[0].details.GetOutcome(); o.HasVisitorCount() != pass.counted || o.GetPendingVisitorCount() != pass.pending {
			t.Errorf("%s: outcome = %v, want counts: %t, with %d visitors pending", pass.name, o, pass.counted, pass.pending)
		}
	}
}

// Pug counts a note's usual visitors once, as it starts, so a later read of next steps that fails must not cost it those
// counts: the next one would count them again, with whatever an import has added since.
func TestFailedNextStepsReadKeepsTheUsualCounts(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, usualVisitors(p, 10)...)
	const n, referrer = 20, "news.example.com"
	f.insert(t, visits(p, "early", n, at(4, 12, 0), 9*time.Minute, referrer)...)
	svc := f.on()
	sourcePass(t, svc, at(4, 12, 10))

	imported := visits(p, "imported", 50, at(2, 0, 0), 12*time.Hour, "")
	for _, e := range slices.Clone(imported) {
		imported = append(imported, click(p, e.DistinctID, e.OccurTime.Add(time.Minute), "Start free"))
	}
	f.insert(t, imported...)
	f.insert(t, visits(p, "late", n, at(4, 12, 10), 4*time.Minute, referrer)...)
	for _, pass := range []struct {
		name string
		run  func(*testing.T, *Service, time.Time) Result
		at   time.Time
		says string // after the headline
	}{
		{"the read fails", f.passWithoutSteps, at(4, 12, 15), ""},
		{"it works again", sourcePass, at(4, 12, 20), " None of them has taken a next step so far; usually 8% do within a day."},
	} {
		if res := pass.run(t, svc, pass.at); res.Extended != 1 || res.Written != 0 {
			t.Errorf("%s: result = %+v, want 1 extended", pass.name, res)
		}
		got := f.sourceNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%s: %d notes, want 1", pass.name, len(got))
		}
		if want := "40 visitors from news.example.com on Mar 4, usually none." + pass.says; got[0].text != want {
			t.Errorf("%s: text = %q, want %q", pass.name, got[0].text, want)
		}
		o := got[0].details.GetOutcome()
		if o.GetUsualVisitorCount() != 128 || o.GetUsualNextStepVisitorCount() != 10 {
			t.Errorf("%s: outcome = %v, want the usual counts of the note's start: 10 of 128", pass.name, o)
		}
		if o.HasVisitorCount() != (pass.says != "") || o.HasUsualComparison() != (pass.says != "") {
			t.Errorf("%s: outcome = %v, want the note's own counts: %t", pass.name, o, pass.says != "")
		}
	}
}

// Past the pass's deadline a note's write would fail as its read of next steps did.
func TestNextStepsReadPastTheDeadlineWritesNoNote(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)
	if err := f.ch.Conn.Exec(t.Context(), "rename table profiles to profiles_away"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(&logs, nil), msg: "notes pass step failed", do: cancel}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	if _, err := f.on().trafficSources(ctx, []Project{{ID: p, Loc: time.UTC}}, sourceNow); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the deadline's too", err)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 2 {
		t.Errorf("%d error lines, want 2, the read's and the deadline's:\n%s", n, logs.String())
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

// An import can bring a site's old page views without the steps that followed
// them, and would make any surge look better than usual.
func TestUsualCountsStartWithTheProject(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.createdAt(t, p, at(1, 0, 0))
	f.insert(t, visits(p, "imported", 200, at(-10, 0, 0), 72*time.Hour, "")...)
	f.insert(t, usualVisitors(p, 10)...)

	const n, referrer = 20, "news.example.com"
	f.insert(t, onDay(p, n, 4, referrer)...)
	sourcePass(t, f.on(), sourceNow)

	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	// quiet's visitors of March 1 to 3 are among them.
	if o := got[0].details.GetOutcome(); o.GetUsualVisitorCount() != 103 || o.GetUsualNextStepVisitorCount() != 10 {
		t.Errorf("usual = %d of %d, want 10 of the 103 visitors since the project was created",
			o.GetUsualNextStepVisitorCount(), o.GetUsualVisitorCount())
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
