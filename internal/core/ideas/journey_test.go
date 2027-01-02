package ideas

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"

	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// dayBegan is when each day of these tests begins.
var dayBegan = at(4, 9, 0)

// named is the thing that events of kind with value are: a page by its path, a button by its text, a screen by its name.
func named(kind, value string) thing {
	return thing{kind: kind, property: map[string]string{"page_view": "$pathname", "click": "text", "screen_view": "screenName"}[kind], value: value}
}

// done is a moment of a day, seconds after it began.
func done(seconds float64, kind string, value ...string) moment {
	return moment{at: after(seconds), thing: named(kind, strings.Join(value, ""))}
}

// searched is a search for something.
func searched(seconds float64, term string) moment {
	m := done(seconds, "search")
	m.term = term
	return m
}

func after(seconds float64) int64 {
	return dayBegan.Add(time.Duration(seconds * float64(time.Second))).UnixMilli()
}

// told says each step in words: its kind with what it was, and how many times when that is more than once.
func told(steps []*ideasv1.Step) []string {
	var out []string
	for _, s := range steps {
		words := []string{s.GetEvent().GetKind()}
		for _, f := range s.GetEvent().GetFilters() {
			words = append(words, cmp.Or(f.GetValue(), strings.Join(f.GetValues(), " ")))
		}
		if s.GetCount() != 1 {
			words = append(words, fmt.Sprint("x", s.GetCount()))
		}
		out = append(out, strings.Join(words, " "))
	}
	return out
}

func TestVisit(t *testing.T) {
	// Each letter is an event of the visit with that name, in the order in which they came, and a dot one that a server sent.
	for _, c := range []struct{ day, reached, cameBack string }{
		{"", "", ""},
		{"aa", "aa", "aa"},
		{"aab", "b", "aa"},
		{"abab", "bb", "aa"},
		{"aba", "aa", "aa"},
		{"abc", "c", "a"},
		{"a.b.", "b.", "a"},
		{".a.b", "b", ".a.b"},
		{"a.a.b", "b", "a.a"},
		{"a..", "a..", "a"},
		{".a", "a", ".a"},
		{"..", "..", ".."},
	} {
		for last, want := range map[bool]string{true: c.reached, false: c.cameBack} {
			var day []moment
			for i, name := range strings.Split(c.day, "") {
				day = append(day, moment{at: int64(i), origin: origin{session: strings.Trim(name, ".")}})
			}
			var got strings.Builder
			before := int64(-1)
			for _, m := range visit(day, last) {
				got.WriteString(cmp.Or(m.session, "."))
				if m.at <= before {
					t.Errorf("%s: not in order any more", c.day)
				}
				before = m.at
			}
			if got.String() != want {
				t.Errorf("of %q the visit is %q, want %q, where the last one is asked for: %t", c.day, got.String(), want, last)
			}
		}
	}
}

func TestTell(t *testing.T) {
	landing := named("page_view", "/guide")
	// Of 100 people so many did each.
	crowd := func(did map[thing]int) habits { return habits{people: 100, did: did} }
	for _, c := range []struct {
		name    string
		did     []moment
		reached float64 // the outcome, in seconds after the day began, and 0 when it is coming back
		habits  habits
		want    []string
	}{
		{name: "nothing"},
		{
			name: "each thing once, where it first was, with its number",
			did:  []moment{done(10, "product_viewed"), done(20, "product_viewed"), done(30, "add_to_cart"), done(50, "product_viewed")},
			want: []string{"product_viewed x3", "add_to_cart"},
		},
		{
			name: "the first four when none tells more than another",
			did:  []moment{done(10, "a"), done(20, "b"), done(30, "c"), done(40, "d"), done(50, "e"), done(60, "e")},
			want: []string{"a", "b", "c", "d"},
		},
		{
			name: "what some do and some don't before what few or most do",
			did:  []moment{done(10, "few"), done(20, "most"), done(30, "half"), done(40, "third"), done(50, "quarter"), done(60, "fifth")},
			habits: crowd(map[thing]int{
				named("few", ""): 2, named("most", ""): 88, named("half", ""): 50, named("third", ""): 33, named("quarter", ""): 25, named("fifth", ""): 20,
			}),
			want: []string{"half", "third", "quarter", "fifth"},
		},
		{
			name: "events before buttons, pages and screens, whatever the others do",
			did: []moment{
				done(10, "page_view", "/pricing"), done(20, "click", "Start free"), done(30, "screen_view", "Home"),
				done(40, "a"), done(50, "b"), done(60, "c"),
			},
			habits: crowd(map[thing]int{named("page_view", "/pricing"): 50, named("click", "Start free"): 40, named("screen_view", "Home"): 30}),
			want:   []string{"page_view /pricing /pricing/", "a", "b", "c"},
		},
		{
			name:   "not what more than nine in ten do",
			did:    []moment{done(10, "nearly"), done(20, "everybody")},
			habits: crowd(map[thing]int{named("nearly", ""): 90, named("everybody", ""): 91}),
			want:   []string{"nearly"},
		},
		{
			name:   "also what everybody does when there are too few to tell",
			did:    []moment{done(10, "everybody")},
			habits: habits{people: 9, did: map[thing]int{named("everybody", ""): 9}},
			want:   []string{"everybody"},
		},
		{
			name:   "not what everybody does when there are ten",
			did:    []moment{done(10, "everybody")},
			habits: habits{people: 10, did: map[thing]int{named("everybody", ""): 10}},
		},
		{
			name: "no button that an event came with",
			did:  []moment{done(10, "click", "Invite"), done(10, "invite_sent"), done(20, "click", "Invite"), done(21, "invite_sent")},
			want: []string{"invite_sent x2"},
		},
		{
			name: "a button whose event came later, and one after an event",
			did:  []moment{done(10, "click", "Invite"), done(11.001, "invite_sent"), done(11.002, "click", "Copy link")},
			want: []string{"click Invite", "invite_sent", "click Copy link"},
		},
		{
			name: "no page or screen that a button opened",
			did: []moment{
				done(10, "click", "See prices"), done(11, "page_view", "/pricing"),
				done(20, "click", "Settings"), done(20, "screen_view", "Settings"),
			},
			want: []string{"click See prices", "click Settings"},
		},
		{
			name: "a page that was there when somebody pressed a button, and one that came later",
			did:  []moment{done(9.5, "page_view", "/docs"), done(10, "click", "See prices"), done(11.001, "page_view", "/pricing")},
			want: []string{"page_view /docs /docs/", "click See prices", "page_view /pricing /pricing/"},
		},
		{
			name: "no page or screen that an event came with, before it or after it",
			did: []moment{
				done(10, "page_view", "/products/hedgehog"), done(11, "product_viewed"),
				done(20, "search"), done(21, "page_view", "/search"),
				done(30, "screen_view", "Cart"), done(30.5, "cart_viewed"),
			},
			want: []string{"product_viewed", "search", "cart_viewed"},
		},
		{
			name: "a page whose event came later",
			did:  []moment{done(10, "page_view", "/plans"), done(11.001, "plan_compared")},
			want: []string{"page_view /plans /plans/", "plan_compared"},
		},
		{
			name: "no page that came with something each time, be it with something else",
			did: []moment{
				done(10, "click", "Cart"), done(10.2, "page_view", "/cart"),
				done(19.8, "add_to_cart"), done(20, "page_view", "/cart"),
			},
			want: []string{"click Cart", "add_to_cart"},
		},
		{
			name: "what came with something only once",
			did: []moment{
				done(10, "page_view", "/cart"), done(10.2, "cart_viewed"), done(20, "page_view", "/cart"),
				done(30, "click", "Invite"), done(30.2, "invite_sent"), done(40, "click", "Invite"),
			},
			want: []string{"page_view /cart /cart/ x2", "cart_viewed", "click Invite x2", "invite_sent"},
		},
		{
			name: "a page with an event and a button that everybody has",
			did: []moment{
				done(10, "page_ready"), done(10, "page_view", "/pricing"),
				done(20, "click", "Accept"), done(20.1, "page_view", "/docs"),
			},
			habits: crowd(map[thing]int{named("page_ready", ""): 99, named("click", "Accept"): 95}),
			want:   []string{"page_view /pricing /pricing/", "page_view /docs /docs/"},
		},
		{
			name:    "only what came before the outcome",
			did:     []moment{done(10, "product_viewed"), done(60, "order_summary"), done(100, "page_view", "/thanks"), done(101, "review_left")},
			reached: 100,
			want:    []string{"product_viewed", "order_summary"},
		},
		{
			name:    "only as often as before the outcome, which can be the same again",
			did:     []moment{done(10, "add_to_cart"), done(100, "add_to_cart"), done(120, "add_to_cart")},
			reached: 100,
			want:    []string{"add_to_cart"},
		},
		{
			name: "nothing that the outcome came with",
			did: []moment{
				done(10, "add_to_cart"), done(99, "click", "Pay"), done(99.2, "page_view", "/paying"), done(99.9, "payment_succeeded"),
			},
			reached: 100,
			want:    []string{"add_to_cart"},
		},
		{
			name:    "a button that was pressed in vain before",
			did:     []moment{done(50, "click", "Pay"), done(99.5, "click", "Pay")},
			reached: 100,
			want:    []string{"click Pay x2"},
		},
		{
			name: "neither the landing nor the home page",
			did:  []moment{done(0, "page_view", "/guide"), done(5, "page_view", "/docs"), done(10, "page_view", "/"), done(15, "page_view", "/guide")},
			want: []string{"page_view /docs /docs/"},
		},
		{
			name: "nothing without a name of its own",
			did: []moment{
				done(1, "page_view"), done(2, "screen_view"), done(3, "click"), done(4, "click", "\u00a0 "), done(5, "app_open"),
				done(6, "page_view", "/caf\xe9"), done(7, "screen_view", " "),
			},
		},
		{
			name: "no button that only answers or goes on",
			did: []moment{
				done(5, "click", "OK"), done(10, "click", "Continue \u2192"), done(15, "click", "Accept all cookies"), done(20, "click", "\u00d7"),
				done(25, "click", "x"), done(26, "click", "12"), done(30, "click", "Continue with the tour"), done(35, "click", "Send"),
				done(40, "click", "\u8d2d\u4e70"), done(45, "click", "Here is more"),
			},
			want: []string{"click Continue with the tour", "click Send", "click \u8d2d\u4e70", "click Here is more"},
		},
		{
			name: "the page that such a button opened",
			did:  []moment{done(10, "click", "Menu"), done(10.2, "page_view", "/menu")},
			want: []string{"page_view /menu /menu/"},
		},
		{
			name: "nothing of signing in or out",
			did: []moment{
				done(5, "user_logged_in"), done(10, "loginSucceeded"), done(15, "otp_entered"), done(20, "page_view", "/auth/callback"),
				done(25, "click", "Log in with Google"), done(30, "click", "Forgot password?"), done(35, "screen_view", "SignIn"), done(40, "signup"),
				done(45, "page_view", "/authors/kim"), done(50, "click", "Sign up"), done(55, "designing_started"),
			},
			want: []string{"signup", "page_view /authors/kim /authors/kim/", "click Sign up", "designing_started"},
		},
		{
			name: "nothing with an email address",
			did: []moment{
				done(1, "page_view", "/u/ada@example.com"), done(3, "page_view", "/u/ada%40example.com/orders"),
				done(5, "click", "Write to ada@example.com"), done(7, "screen_view", "ada@example.com"), done(9, "page_view", "/@ada/posts"),
			},
			want: []string{"page_view /@ada/posts /@ada/posts/"},
		},
		{
			name: "a page beside a button with an email address",
			did:  []moment{done(10, "click", "ada@example.com"), done(10.2, "page_view", "/account")},
			want: []string{"page_view /account /account/"},
		},
		{
			name: "what somebody searched for",
			did:  []moment{searched(10, "hedgehog"), searched(20, "hedgehog")},
			want: []string{"search hedgehog x2"},
		},
		{
			name: "searches for more than one thing",
			did:  []moment{searched(10, "hedgehog"), searched(20, "fox")},
			want: []string{"search x2"},
		},
		{
			name: "searches of which one says nothing",
			did:  []moment{searched(10, "hedgehog"), searched(20, "")},
			want: []string{"search x2"},
		},
		{
			name: "a search for an email address",
			did:  []moment{searched(10, "ada@example.com")},
			want: []string{"search"},
		},
		{
			name:   "how many search is the same whatever they search for",
			did:    []moment{searched(10, "hedgehog")},
			habits: crowd(map[thing]int{named("search", ""): 91}),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var reached int64
			if c.reached != 0 {
				reached = after(c.reached)
			}
			steps := tell(c.did, landing, reached, c.habits)
			if got := told(steps); !slices.Equal(got, c.want) {
				t.Errorf("the steps are %q, want %q", got, c.want)
			}
			for _, s := range steps {
				if err := protovalidate.Validate(s); err != nil {
					t.Errorf("%v can't be an idea's event: %v", s, err)
				}
			}
		})
	}
}

// Each step has the first time it was done, also when a later one is told for another reason.
func TestTellWhen(t *testing.T) {
	steps := tell([]moment{done(90, "product_viewed"), done(100.25, "add_to_cart"), done(120, "product_viewed")}, thing{}, 0, habits{})
	var got []time.Time
	for _, s := range steps {
		got = append(got, s.GetFirstTime().AsTime())
	}
	if want := []time.Time{dayBegan.Add(90 * time.Second), dayBegan.Add(100*time.Second + 250*time.Millisecond)}; !slices.Equal(got, want) {
		t.Errorf("the steps were at %v, want %v", got, want)
	}
}
