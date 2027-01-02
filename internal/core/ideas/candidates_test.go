package ideas

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/wellknown"
)

// A name is enough to know that nobody can be asked to do something: it signs in, it went wrong or was undone, or it is a button
// that means something only where it stands.
func TestWhatPeopleCanBeAskedToDo(t *testing.T) {
	for _, c := range []struct {
		kind        string // of an event when empty
		can, cannot []string
	}{
		{
			"page_view",
			[]string{"/pricing", "/blog/designing-a-logo", "/authors", "/signup", "/cancel-any-time", "/ok"},
			[]string{"/login", "/users/sign_in", "/auth/callback", "/reset-password"},
		},
		{
			"click",
			[]string{"Start free", "Add a photo", "Save 20 percent", "Next lesson", "Home loans", "\u0437\u0430\u043a\u0430\u0437\u0430\u0442\u044c"},
			[]string{
				"OK", "Send", " save ", "Verify!", // of a form or a dialog
				"Log in", "Cancel plan", "Unsubscribe", "Close menu", "arrow_back", "2026",
			},
		},
		{
			"",
			[]string{"tour_taken", "inviteSent", "design_shared", "author_followed", "lesson_finished", "endless_mode_played", "ok"},
			[]string{
				"signin", "signed_in", "userLoggedOut", "otp_verified", "password_changed",
				"upload_failed", "plan_canceled", "emailUnsubscribed", "account_disconnected", "team_left", "trial_ended", "plan_renewed",
			},
		},
	} {
		var got []string
		for _, name := range slices.Concat(c.cannot, c.can) {
			one := thing{kind: c.kind, value: name}
			if c.kind == "" {
				one = thing{kind: name}
			}
			if one.askable() {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, c.can) {
			t.Errorf("of kind %q people can be asked to do %q, want %q", c.kind, got, c.can)
		}
	}
}

// Each of pug's own kinds is decided here. A new one fails this until somebody decides whether people can be asked to do it, unless its
// name says so already.
func TestWhichOfPugsKindsPeopleCanBeAskedToDo(t *testing.T) {
	want := []string{
		"add_to_cart", "api_key_created", "app_install", "audio_completed", "audio_started", "cart_viewed", "chat_attachment_downloaded",
		"chat_attachment_uploaded", "chat_call_joined", "chat_call_recording_started", "chat_call_screen_shared", "chat_call_started", "chat_created",
		"chat_joined", "chat_member_added", "chat_message_pinned", "chat_message_sent", "chat_reaction_added", "checkout_started",
		"checkout_step_completed", "coupon_applied", "email_verified", "export_completed", "export_started", "feature_used", "feedback_submitted",
		"file_downloaded", "file_uploaded", "filter_applied", "help_article_viewed", "integration_connected", "invite_accepted", "invite_sent",
		"mcp_prompt_used", "mcp_resource_read", "mcp_tool_called", "mfa_enabled", "notification_clicked", "nps_submitted", "payment_method_added",
		"product_list_viewed", "product_viewed", "purchase", "recommendation_clicked", "search", "search_result_clicked", "share",
		"signup", "sort_changed", "subscription_started", "support_chat_started", "survey_completed", "survey_started",
		"trial_started", "video_completed", "video_started", "wishlist_added", "workspace_created", "workspace_joined", "workspace_settings_updated",
	}
	var got []string
	for _, kind := range slices.Sorted(maps.Keys(wellknown.Events())) {
		if !wellknown.Passive(kind) && !slices.Contains(unasked, kind) && (thing{kind: kind}).askable() {
			got = append(got, kind)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("people can be asked to do %q, want %q", got, want)
	}
}

// presses is a click on something with this text.
func presses(who string, t time.Time, text string) testutil.Event {
	e := acts(who, t, "click")
	e.Custom = map[string]string{"text": text}
	return e
}

// crew are n people who come from March 10 on and all do the same.
type crew struct {
	name string
	n    int
	did  func(who string, came time.Time) []testutil.Event
	want []string // what one reads of it: how many did what, and how many of them reached the outcome afterwards
}

// readThings reads what all crews do at once, since a query takes as long for one. Each does things that no other does.
func readThings(t *testing.T, crews []crew, outcome []stored, w window) []candidate {
	t.Helper()
	var events []testutil.Event
	var want []string
	for _, c := range crews {
		for i := range c.n {
			events = append(events, c.did(fmt.Sprint(c.name, " ", i), at(10+i%3, 9, i))...)
		}
		want = append(want, c.want...)
	}
	found := hears(t, events, outcome, w)
	var got []string
	for _, c := range found {
		one := fmt.Sprintf("%v %s, %v reached", c.did.n(), strings.TrimSpace(c.kind+" "+c.value), c.did.reached)
		if c.people != c.did.n() {
			one += fmt.Sprintf(", by %v people", c.people)
		}
		got = append(got, one)
	}
	if !slices.IsSortedFunc(found, func(a, b candidate) int {
		if a.isEvent() != b.isEvent() {
			return cmp.Compare(rank(a.thing), rank(b.thing))
		}
		return cmp.Compare(b.did.n(), a.did.n())
	}) {
		t.Errorf("found %q, want events first, and of each the most done", got)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
	return found
}

// hears is what a search hears of in these events.
func hears(t *testing.T, events []testutil.Event, outcome []stored, w window) []candidate {
	t.Helper()
	ch := newClickHouse(t)
	q, err := ask(project(t, ch, events), outcome, w)
	if err != nil {
		t.Fatal(err)
	}
	found, err := reads(insights.NewExecutor(ch)).candidates(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestWhatVisitorsDid(t *testing.T) {
	minute := func(came time.Time, n int) time.Time { return came.Add(time.Duration(n) * time.Minute) }
	// after is what they do once they landed on the home page, a minute apart.
	after := func(did ...func(who string, t time.Time) testutil.Event) func(string, time.Time) []testutil.Event {
		return func(who string, came time.Time) []testutil.Event {
			out := []testutil.Event{sees(who, came, "/")}
			for i, d := range did {
				out = append(out, d(who, minute(came, i+1)))
			}
			return out
		}
	}
	event := func(kind string) func(string, time.Time) testutil.Event {
		return func(who string, t time.Time) testutil.Event { return acts(who, t, kind) }
	}
	page := func(path string) func(string, time.Time) testutil.Event {
		return func(who string, t time.Time) testutil.Event { return sees(who, t, path) }
	}
	button := func(text string) func(string, time.Time) testutil.Event {
		return func(who string, t time.Time) testutil.Event { return presses(who, t, text) }
	}
	readThings(t, []crew{
		{"an event", 12, after(event("search")), []string{`12 search, 0 reached`}},
		{"ten are enough", 10, after(event("just_enough")), []string{`10 just_enough, 0 reached`}},
		{"nine aren't", 9, after(event("too_few")), nil},
		{"before they sign up", 12, after(event("tour_taken"), event("signup")), []string{`12 tour_taken, 12 reached`}},
		{"after they signed up", 12, after(event("signup"), event("profile_filled_in")), nil},
		{"twice in a visit", 12, after(event("song_played"), event("song_played")), []string{`12 song_played, 0 reached`}},
		{"in two visits each", 6, func(who string, came time.Time) []testutil.Event {
			next := came.Add(3 * day)
			return []testutil.Event{sees(who, came, "/"), acts(who, minute(came, 1), "note_saved"), sees(who, next, "/"), acts(who, minute(next, 1), "note_saved")}
		}, []string{`12 note_saved, 0 reached, by 6 people`}},
		{"a page, with a slash at its end or without", 12, func(who string, came time.Time) []testutil.Event {
			path := "/pricing"
			if came.Minute()%2 == 0 {
				path += "/"
			}
			return []testutil.Event{sees(who, came, "/"), sees(who, minute(came, 1), path)}
		}, []string{`12 page_view /pricing, 0 reached`}},
		{"two slashes, which no goal's filter would match", 12, after(page("/offer//")), nil},
		{"the home page again", 12, after(page("/")), nil},
		{"a path that isn't text", 12, after(page("/not-utf8-\xff")), nil},
		{"landing on a page, also when they open it again", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came, "/blog"), sees(who, minute(came, 1), "/"), sees(who, minute(came, 2), "/blog")}
		}, nil},
		{"a button", 12, after(button("Start free")), []string{`12 click Start free, 0 reached`}},
		{"a text too long for one", 12, after(button("A paragraph, which is far too long for a button")), nil},
		{"a text of spaces", 12, after(button("  ")), nil},
		{"a text that Postgres can't store", 12, after(button("Start\x00now")), nil},
		{"a path too long for an idea, in bytes", 12, after(page("/" + strings.Repeat("\U0001F415", 1022))), nil},
		{"what nobody can be asked to do", 12, after(
			event("scroll"), event("player_heartbeat"), event("pageview"), event("upload_failed"), page("/login"), button("OK"),
		), nil},
		{"a cookie banner", 12, after(func(who string, t time.Time) testutil.Event {
			e := presses(who, t, "Fine by me")
			e.Custom["class"] = "btn cookie-consent__accept"
			return e
		}), nil},
		{"another one, by its id", 12, after(func(who string, t time.Time) testutil.Event {
			e := presses(who, t, "All of them")
			e.Custom["id"] = "onetrust-accept-btn-handler"
			return e
		}), nil},
		{"a page with somebody's address", 12, after(page("/u/kim@example.com")), nil},
		{"what came while they were away, by its kind or by its mark", 12, after(
			event("payment_succeeded"),
			func(who string, t time.Time) testutil.Event { return whileAway(acts(who, t, "report_mailed")) },
			func(who string, t time.Time) testutil.Event { return whileAway(sees(who, t, "/news")) },
			func(who string, t time.Time) testutil.Event { return whileAway(presses(who, t, "Play the next one")) },
		), nil},
		{"bots", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{with(sees(who, came, "/"), autoprop.PropBot, "true"), with(acts(who, minute(came, 1), "crawled"), autoprop.PropBot, "true")}
		}, nil},
		{"a server, without a visit", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{acts(who, came, "invoice_sent")}
		}, nil},
		{"without cookies", 12, func(who string, came time.Time) []testutil.Event {
			return after(event("video_started"))("cookieless-"+who, came)
		}, []string{`12 video_started, 0 reached`}},
	}, about(does("signup"), does("nothing")), window{at(5, 0, 0), at(20, 0, 0)})
}

// Events, pages and buttons have their own places. Else 200 kinds of events would leave none for the pages and the buttons, though a
// search tries hardly any of those kinds.
func TestASearchHearsOfAllThree(t *testing.T) {
	var events []testutil.Event
	for i := range fewestKnown {
		who, came := fmt.Sprint("v", i), at(10, 9, i)
		events = append(events, sees(who, came, "/"))
		for j := range mostKnown + 1 {
			then := came.Add(time.Duration(j+1) * time.Second)
			events = append(events, acts(who, then, fmt.Sprint("step_", j)), sees(who, then, fmt.Sprint("/page/", j)), presses(who, then, fmt.Sprint("Go to ", j)))
		}
	}
	got := map[string]int{}
	for _, c := range hears(t, events, about(does("signup"), does("nothing")), window{at(5, 0, 0), at(20, 0, 0)}) {
		if c.isEvent() {
			got["event"]++
		} else {
			got[c.kind]++
		}
	}
	if want := map[string]int{"event": mostKnown, "page_view": mostKnown, "click": mostKnown}; !maps.Equal(got, want) {
		t.Errorf("a search hears of %v, want %v", got, want)
	}
}

// For coming back, what counts is what new people did in their first 24 hours.
func TestWhatNewPeopleDid(t *testing.T) {
	readThings(t, []crew{
		{"comes back", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came, "/"), acts(who, came.Add(time.Hour), "search"), sees(who, came.Add(8*day), "/")}
		}, []string{`12 search, 12 reached`}},
		{"on the second day", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came, "/"), acts(who, came.Add(day), "came_late")}
		}, nil},
		{"past midnight", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came, "/"), acts(who, came.Add(day-time.Minute), "stayed_up")}
		}, []string{`12 stayed_up, 0 reached`}},
		{"had come before", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came.Add(-30*day), "/"), sees(who, came, "/"), acts(who, came.Add(time.Hour), "renewed")}
		}, nil},
		{"without cookies", 12, func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees("cookieless-"+who, came, "/"), acts("cookieless-"+who, came.Add(time.Hour), "video_started")}
		}, nil},
	}, about(nil, does("nothing")), window{at(5, 0, 0), at(20, 0, 0)})
}

// Somebody did it lately, or nobody can do it any more.
func TestWhenItWasLastDone(t *testing.T) {
	did := func(kind string, until int) func(string, time.Time) []testutil.Event {
		return func(who string, came time.Time) []testutil.Event {
			return []testutil.Event{sees(who, came, "/"), acts(who, came.Add(time.Duration(until)*time.Minute), kind)}
		}
	}
	found := readThings(t, []crew{
		{"searches", 12, did("search", 5), []string{`12 search, 0 reached`}},
		{"shares", 11, did("share", 50), []string{`11 share, 0 reached`}},
	}, about(does("signup"), does("nothing")), window{at(5, 0, 0), at(20, 0, 0)})
	want := map[string]time.Time{"search": at(12, 9, 11).Add(5 * time.Minute), "share": at(12, 9, 8).Add(50 * time.Minute)}
	for _, c := range found {
		if !c.last.Equal(want[c.kind]) {
			t.Errorf("the last %s was at %v, want %v", c.kind, c.last, want[c.kind])
		}
	}
}

// On a project with a website and an app, everybody who opens the sign-up page signs up, and most sign up in the app. The page
// is another name for it all the same. Signing up and saving a card are two things, though everybody who saves one had signed up.
func TestTwoNamesForTheSamePeople(t *testing.T) {
	onSite := func(who string, came time.Time) []testutil.Event {
		out := []testutil.Event{sees(who, came, "/"), sees(who, came.Add(time.Minute), "/join"), acts(who, came.Add(2*time.Minute), "joined")}
		if came.Minute()%2 == 0 {
			out = append(out, acts(who, came.Add(3*time.Minute), "card_saved"))
		}
		return out
	}
	inApp := func(who string, came time.Time) []testutil.Event {
		return []testutil.Event{acts(who, came, "app_open"), acts(who, came.Add(time.Minute), "joined"), acts(who, came.Add(2*time.Minute), "member_added")}
	}
	found := readThings(t, []crew{
		{"on the website", 20, onSite, []string{`20 page_view /join, 0 reached`, `10 card_saved, 0 reached`}},
		{"in the app", 30, inApp, []string{`50 joined, 0 reached`, `30 member_added, 0 reached`}},
	}, about(does("signup"), does("nothing")), window{at(5, 0, 0), at(20, 0, 0)})
	of := map[thing]candidate{}
	for _, c := range found {
		of[c.thing] = c
	}
	page, joined, saved, added := named("page_view", "/join"), named("joined", ""), named("card_saved", ""), named("member_added", "")
	for _, c := range []struct {
		a, b thing
		want float64
	}{
		{page, joined, 1}, // among those who were on the website
		{page, saved, 0.5},
		{joined, saved, 0.2}, // among everybody, since an event can be sent from anywhere
		{joined, added, 0.6},
		{page, added, 0},
	} {
		if got := of[c.a].overlap(of[c.b]); got != c.want {
			t.Errorf("%s and %s overlap by %v, want %v", c.a, c.b, got, c.want)
		}
		if a, b := of[c.a].overlap(of[c.b]), of[c.b].overlap(of[c.a]); a != b {
			t.Errorf("%s and %s overlap by %v, and the other way round by %v", c.a, c.b, a, b)
		}
	}
}

// hashes are of those from the ith to before the nth of many people, as a search reads them of a thing that they did.
func hashes(i, n int, site bool) []uint64 {
	rnd := rand.New(rand.NewPCG(7, 7))
	var out []uint64
	for j := range n {
		if h := rnd.Uint64() &^ 1; j >= i {
			if site {
				h |= 1
			}
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out[:min(len(out), mostHashes)]
}

// Of what many did, a search reads only some who did it, and still knows how many two things have in common.
func TestOverlapOfWhatManyDid(t *testing.T) {
	many := candidate{thing: named("opened", ""), some: hashes(0, 50_000, false)}
	for _, c := range []struct {
		name string
		some []uint64
		want float64
	}{
		{"the same people", hashes(0, 50_000, false), 1},
		{"most of them", hashes(2_500, 50_000, false), 0.95},
		{"as many again beside them", hashes(0, 100_000, false), 0.5},
		{"a few of them", hashes(0, 200, false), 0.004},
		{"others", hashes(50_000, 100_000, false), 0},
		{"nobody", nil, 0},
	} {
		got := many.overlap(candidate{thing: named("closed", ""), some: c.some})
		if math.Abs(got-c.want) > 0.03 {
			t.Errorf("%s: they overlap by %v, want about %v", c.name, got, c.want)
		}
	}
}

// rank is 0 for an event, and 1 for a page or a button.
func rank(t thing) int {
	if t.isEvent() {
		return 0
	}
	return 1
}

// did is a thing that the arrivals from the ith to before the nth did, each of them somebody else, and the last of them on April 20.
func did(kind, value string, i, n int) candidate {
	return candidate{thing: named(kind, value), did: side{not: float64(n - i)}, people: float64(n - i), last: at(51, 9, 0), some: hashes(i, n, true)}
}

// pages are n of them, each opened by 400 others, the first by the most.
func pages(n, from int) (out []candidate) {
	for i := range n {
		out = append(out, did("page_view", fmt.Sprint("/", i), from+1000*i, from+1000*i+400-i))
	}
	return out
}

func paths(n int) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprint("page_view /", i))
	}
	return out
}

// tries is what a search tries of what it found.
func tries(found []candidate, who counted, since time.Time, outcome *ideasv1.Outcome, own []stored, tried []thing) []candidate {
	possible, theirs := could(found, who, since, outcome, own)
	return choose(possible, theirs, tried, fewestTry)
}

func TestWhatASearchTries(t *testing.T) {
	came := counted{came: side{not: 1000, reached: 1000}, onSite: side{not: 400, reached: 300}}
	since := at(30, 0, 0)
	own := func(events ...*commonv1.EventFilter) []stored { return about(nil, events...) }
	until := func(c candidate, last time.Time) candidate { c.last = last; return c }
	by := func(c candidate, people float64) candidate { c.people = people; return c }
	reaching := func(c candidate, reached float64) candidate {
		c.did = side{reached: reached, not: c.did.n() - reached}
		return c
	}
	for _, c := range []struct {
		name    string
		outcome *ideasv1.Outcome // coming back when unset
		found   []candidate
		own     []stored // the project's ideas
		tried   []thing  // by earlier searches
		want    []string
	}{
		{name: "nothing"},
		{
			name:  "what a hundred did or more",
			found: []candidate{did("a", "", 0, 100), did("b", "", 200, 299)},
			want:  []string{"a"},
		},
		{
			name:  "what a hundred people did, and not what somebody on the team does every day",
			found: []candidate{by(did("page_view", "/orders", 0, 365), 1), by(did("a", "", 400, 765), 99), by(did("b", "", 800, 1165), 100)},
			want:  []string{"b"},
		},
		{
			name:  "what at most 8 in 10 did",
			found: []candidate{did("a", "", 0, 1601), did("b", "", 400, 2000)},
			want:  []string{"b"},
		},
		{
			name:  "what at most 60 places hold, the project's own events first",
			found: append(pages(70, 1000), did("rare", "", 0, 120)),
			want:  append(paths(59), "rare"), // the most done first all the same
		},
		{
			name:  "what somebody did lately",
			found: []candidate{until(did("a", "", 0, 200), since), until(did("b", "", 300, 500), since.Add(-time.Millisecond))},
			want:  []string{"a"},
		},
		{
			name: "nothing that is an idea of the project's, however that is written",
			found: []candidate{
				did("search", "", 0, 200), did("page_view", "/a", 300, 500), did("page_view", "/b", 600, 800), did("page_view", "/c", 900, 1100), did("click", "D", 1200, 1400),
				did("page_view", "/e", 1500, 1700),
			},
			own: own(does("search"), does("page_view", is("$pathname", "/a")), does("page_view", is("$pathname", "/b/")),
				does("page_view", in("$pathname", "/c/", "/c")), does("click", is("text", "D")),
				does("page_view", is("$pathname", "/e"), is("$country", "NL"))),
			want: []string{"page_view /e"}, // that one is about some of those who open it
		},
		{
			name:    "no page that is the goal itself, however that is written",
			outcome: reaches(does("page_view", is("$pathname", "/thanks"))),
			found:   []candidate{did("page_view", "/thanks", 0, 200), did("page_view", "/offer", 300, 500)},
			want:    []string{"page_view /offer"},
		},
		{
			name:    "no other name for reaching the goal",
			outcome: reaches(does("signup")),
			found: []candidate{
				reaching(did("signup_done", "", 0, 1000), 1000), // everybody who signs up, just before
				reaching(did("form_opened", "", 0, 1300), 1000), // some of whom don't
				reaching(did("paid_plan", "", 0, 700), 700),     // some of those who do
			},
			want: []string{"form_opened", "paid_plan"},
		},
		{
			name:    "no page either that is one for those on the website, while the others sign up in the app",
			outcome: reaches(does("signup")),
			found: []candidate{
				reaching(did("page_view", "/signup", 0, 310), 300),
				reaching(did("page_view", "/offer", 400, 710), 200), // a third of those who sign up there don't open it
			},
			want: []string{"page_view /offer"},
		},
		{
			name: "an event before a page and a page before a button when the same people do them",
			found: []candidate{
				did("click", "Join", 0, 300), did("page_view", "/join", 5, 300), did("joined", "", 10, 300),
				did("click", "Prices", 400, 700), did("page_view", "/pricing", 405, 700),
			},
			want: []string{"page_view /pricing", "joined"},
		},
		{
			name:  "both when they are only mostly the same",
			found: []candidate{did("page_view", "/join", 0, 300), did("joined", "", 60, 300)},
			want:  []string{"page_view /join", "joined"},
		},
		{
			name:  "of two events that are one, the one that more people do",
			found: []candidate{did("b", "", 0, 300), did("a", "", 5, 300)},
			want:  []string{"b"},
		},
		{
			name:  "of two events that are one, the one that was tried before",
			found: []candidate{did("b", "", 0, 300), did("a", "", 5, 300)},
			tried: []thing{named("a", "")},
			want:  []string{"a"},
		},
		{
			name:  "no other name for an idea of the project's",
			found: []candidate{did("joined", "", 0, 300), did("click", "Join", 5, 300)},
			own:   own(does("click", is("text", "Join"))),
		},
		{
			name:  "one name of something that few do is enough to leave the other out",
			found: []candidate{did("page_view", "/join", 0, 102), did("joined", "", 3, 102)}, // 99 joined
			want:  []string{"page_view /join"},
		},
	} {
		outcome := c.outcome
		if outcome == nil {
			outcome = comesBack()
		}
		var got []string
		for _, one := range tries(c.found, came, since, outcome, c.own, c.tried) {
			got = append(got, strings.TrimSpace(one.kind+" "+one.value))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: a search tries %q, want %q", c.name, got, c.want)
		}
	}
}

// Without a minimum it is what a search will try once more people have come: what few did as well, and still no other name for an
// idea of the project's, and no more than there is room for.
func TestWhatASearchWillTry(t *testing.T) {
	found := append(pages(mostTried, 1000), did("rare", "", 0, 10), did("joined", "", 100, 120), did("click", "Join", 100, 120))
	possible, theirs := could(found, counted{came: side{not: 1e6}}, at(30, 0, 0), comesBack(), about(nil, does("joined")))
	var got []string
	for _, one := range choose(possible, theirs, nil, 0) {
		got = append(got, strings.TrimSpace(one.kind+" "+one.value))
	}
	if want := append(paths(mostTried-1), "rare"); !slices.Equal(got, want) {
		t.Errorf("a search will try %q, want %q", got, want)
	}
}

// The most done first, and no more than a search has room for.
func TestASearchTriesSoManyThings(t *testing.T) {
	var found []candidate
	for i := range mostTried + 5 {
		found = append(found, did(fmt.Sprint("step_", i), "", 1000*i, 1000*i+300-i))
	}
	got := tries(found, counted{came: side{not: 1e6}}, at(30, 0, 0), comesBack(), nil, nil)
	if len(got) != mostTried || got[0].kind != "step_0" || got[mostTried-1].kind != fmt.Sprint("step_", mostTried-1) {
		t.Errorf("a search tries %d things, from %v to %v, want the %d most done", len(got), got[0].kind, got[len(got)-1].kind, mostTried)
	}
}
