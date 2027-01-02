package goals

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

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
// them in ClickHouse.
func TestNextStepRule(t *testing.T) {
	ch := newClickHouse(t)
	const p = "site"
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
		"booking_form_sent":     true,
		"member_signed_up":      true,
		"early_signup":          true,
		"signUpCompleted":       true,
		"sign-up":               true,
		"account_registered":    true,
		"registration_done":     true,
		"newsletter_subscribed": true,
		"demo2_requested":       true,
		"order_placed":          true,
		"preorder_placed":       true,
		"check_out_started":     true,
		"contact_pressed":       true,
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
		"registry_entry_changed": false,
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
		"signup_blocked":          false,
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
		"subscription_renewed":  false,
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
	// Only a click is judged by its text and its link.
	add("angry click on a call to action", false, "rage_click", "/", map[string]string{"text": "Book now", "href": "https://wa.me/redacted"})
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
	testutil.InsertEvents(t.Context(), t, ch, events...)
	steps := matched(t, ch, chq.NewQuery().
		Select("toString(e.event_id)").
		From("events e").
		Where(chq.Eq("e.project_id", p), NextStep()))
	for _, c := range cases {
		if got := slices.Contains(steps, c.e.EventID); got != c.want {
			t.Errorf("%s: a next step = %t, want %t", c.name, got, c.want)
		}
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

func TestGoalPage(t *testing.T) {
	ch := newClickHouse(t)
	want := []string{
		"/thank-you", "/pricing", "/contact-us", "/book-a-demo", "/order/confirmation", "/en/contact.html", "/checkout/success",
	}
	paths := append([]string{
		"/blog", "/blog/how-to-book-a-cheap-flight", "/about", "/order/cancelled", "/order/12345", "/success-stories",
	}, want...)
	got := matched(t, ch, chq.NewQuery().
		Select("path").
		From("(SELECT arrayJoin(['"+strings.Join(paths, "', '")+"']) AS path)").
		Where(goalPage("path")))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("pages that look like a goal = %v, want %v", got, want)
	}
}

func TestWordsAreTheSameInSQL(t *testing.T) {
	ch := newClickHouse(t)
	texts := []string{"tour_booked", "tourBooked", "tour-booked", "/sign-in/", "ABTest", "x__y2Z", "\u00dcberweisen", "", "loggedIn"}
	got := matched(t, ch, chq.NewQuery().
		Select(Words("text")).
		From("(SELECT arrayJoin(['"+strings.Join(texts, "', '")+"']) AS text)"))
	var want []string
	for _, text := range texts {
		want = append(want, InWords(text))
	}
	if !slices.Equal(got, want) {
		t.Errorf("SQL has the words %q, want them as Go has them, %q", got, want)
	}
	if want := "tour Booked"; InWords("tourBooked") != want {
		t.Errorf("the words are %q, want %q", InWords("tourBooked"), want)
	}
}

func TestComesByItself(t *testing.T) {
	ch := newClickHouse(t)
	want := []string{
		"heartbeat", "video_heartbeat", "user_engagement", "pageEngaged", "foreground_time", "app_background", "active_time", "time-spent", "session_start",
		"application_backgrounded", "sessionEnded", "pageview", "PageViewed", "Screen_Views", "$session_start", "_page_view_",
	}
	kinds := append([]string{
		"invite_sent", "pricing_page_viewed", "session_booked", "workout_session_started", "background_changed", "remove_background",
		"best_time_picked", "page_shared", "engagement_ring_viewed",
	}, want...)
	got := matched(t, ch, chq.NewQuery().
		Select("kind").
		From("(SELECT arrayJoin(['"+strings.Join(kinds, "', '")+"']) AS kind)").
		Where(ComesByItself("kind")))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("kinds that come by themselves = %v, want %v", got, want)
	}
}

// matched returns the one string column of q's rows.
func matched(t *testing.T, ch driver.Conn, q *chq.Query) []string {
	t.Helper()
	query, args, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ch.Query(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}
