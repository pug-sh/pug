package ideas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/tzx"
)

// newClickHouse is an empty ClickHouse database that keeps every copy of an event.
func newClickHouse(t *testing.T) driver.Conn {
	t.Helper()
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t).Conn
	if err := ch.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	return ch
}

// reads is a Service that only reads, from ch.
func reads(ch reader) *Service { return &Service{ch: ch, room: semaphore.NewWeighted(mostRead)} }

// see is what s reads.
func (s *Service) see(t *testing.T, project string, ideas []stored, w window) (c crowd, n counted) {
	t.Helper()
	if err := s.read(t.Context(), project, ideas, w, func(came crowd, who counted) { c, n = came, who }); err != nil {
		t.Fatal(err)
	}
	return c, n
}

// at is h:m UTC on March d, 2026.
func at(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, time.UTC) }

// inIndia is h:m on March d, 2026, in India, where the day begins at 18:30 UTC.
func inIndia(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, india) }

var india = time.FixedZone("Asia/Kolkata", 5*60*60+30*60)

// acts is an event of kind that who did at t, on that hour's visit.
func acts(who string, t time.Time, kind string) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), DistinctID: who, Kind: kind, SessionID: visitAt(t), Auto: map[string]string{}, OccurTime: t,
	}
}

// visitAt is the session that everybody is on at t, by the clock that t has. Each hour has one of its own.
func visitAt(t time.Time) string {
	return uuid.NewSHA1(uuid.Nil, []byte(t.Format("2006-01-02 15"))).String()
}

// unseen is the event as a server sends it, which knows no session.
func unseen(e testutil.Event) testutil.Event {
	e.SessionID = uuid.Nil.String()
	return e
}

func sees(who string, t time.Time, path string) testutil.Event {
	return with(acts(who, t, "page_view"), attribution.PropPathname, path)
}

// plays is an event with a property of the project's own.
func plays(who string, t time.Time, title string) testutil.Event {
	e := acts(who, t, "play")
	e.Custom = map[string]string{"title": title}
	return e
}

func with(e testutil.Event, property, value string) testutil.Event {
	e.Auto[property] = value
	return e
}

// whileAway is the event as one that came while who it is about wasn't there.
func whileAway(e testutil.Event) testutil.Event { return with(e, autoprop.PropPassive, "true") }

// about is ideas that who does one of events reaches outcome more often, or comes back when it is nil.
func about(outcome *commonv1.EventFilter, events ...*commonv1.EventFilter) []stored {
	reached := comesBack()
	if outcome != nil {
		reached = reaches(outcome)
	}
	var out []stored
	for i, event := range events {
		out = append(out, stored{Idea: ideasv1.Idea_builder{Event: event, Outcome: reached}.Build(), tries: i + 1})
	}
	return out
}

// project puts events into a project of their own.
func project(t *testing.T, ch driver.Conn, events []testutil.Event) string {
	t.Helper()
	id := uuid.NewString()
	insert(t, ch, id, events)
	return id
}

// insert has each event come in as it happened, unless it says when it did.
func insert(t *testing.T, ch driver.Conn, project string, events []testutil.Event) {
	t.Helper()
	for i := range events {
		events[i].ProjectID = project
		events[i].InsertTime = cmp.Or(events[i].InsertTime, events[i].OccurTime)
	}
	testutil.InsertEvents(t.Context(), t, ch, events...)
}

// behaves says of the ith visitor whether they invite a friend, and whether they stay: they sign up that day and are back 8 days
// later. Of those who invite 9 in 10 stay, of the others 1 in 5.
func behaves(i int) (invites, stays bool) {
	if i%3 == 0 {
		return true, i%10 != 9
	}
	return false, i%5 == 0
}

// visitors are n who come from first on, one every 8 hours.
func visitors(name string, n int, first time.Time) []testutil.Event {
	var out []testutil.Event
	for i := range n {
		who, came := fmt.Sprint(name, i), first.Add(time.Duration(i)*8*time.Hour)
		out = append(out, sees(who, came, "/"))
		invites, stays := behaves(i)
		if invites {
			out = append(out, acts(who, came.Add(time.Minute), "invite_sent"))
		} else {
			out = append(out, acts(who, came.Add(time.Minute), "search"))
		}
		if stays {
			out = append(out, acts(who, came.Add(5*time.Minute), "signup"), sees(who, came.Add(8*day), "/"))
		}
	}
	return out
}

// identify makes the anonymous id one person's with the external one, as identify() does.
func identify(t *testing.T, ch driver.Conn, project, anonymous, external string) {
	t.Helper()
	profile := uuid.NewString()
	for insert, id := range map[string]string{
		"insert into profiles (project_id, id, external_id, properties) values (?, ?, ?, '{}')": external,
		"insert into profile_aliases (project_id, profile_id, alias_id) values (?, ?, ?)":       anonymous,
	} {
		if err := ch.Exec(t.Context(), insert, project, profile, id); err != nil {
			t.Fatal(err)
		}
	}
}

// inWords says of each arrival when it was, whether the same person had come on an earlier day, what they landed on and did,
// and whether they reached the outcome.
func inWords(c crowd, ideas ...string) []string {
	var out []string
	came := map[uint32]bool{}
	for _, a := range c.arrivals {
		words := []string{a.at.Format("2 15:04")}
		if came[a.who] {
			words = append(words, "again")
		}
		came[a.who] = true
		if g := c.groups[a.group]; g.system != "" || g.source != "" {
			words = append(words, "on", g.system, "from", g.source)
		}
		for i, idea := range ideas {
			if a.landed>>i&1 == 1 {
				words = append(words, "landed on", idea)
			}
			if _, did := a.deed(i); did {
				words = append(words, idea)
			}
		}
		if a.reached {
			words = append(words, "reached")
		}
		out = append(out, strings.Join(words, " "))
	}
	return out
}

// agree fails unless a count says of the arrivals what one gets by counting them.
func agree(t *testing.T, c crowd, n counted) {
	t.Helper()
	var first time.Time
	if len(c.arrivals) > 0 {
		first = c.arrivals[0].at
	}
	if want := c.counts(); n.came != want.came || !slices.Equal(n.did, want.did) || !n.first.Equal(first) {
		t.Errorf("the count says %+v, the arrivals %+v", n, want)
	}
}

// scene is what some people do, and what one reads of it.
type scene struct {
	name     string
	did      []testutil.Event
	copies   int      // of each event, beside the first
	signedIn string   // the id that ada's visits end up under
	want     []string // in words
}

// stage puts all scenes into one project, since a query takes as long for one. Each has people of its own, and what they do
// is moved by a second for each scene before theirs.
func stage(t *testing.T, ch driver.Conn, scenes []scene) string {
	t.Helper()
	id := uuid.NewString()
	var inserts [][]testutil.Event // one keeps only one copy of an event
	for i, c := range scenes {
		own := fmt.Sprint(" of scene ", i)
		for _, e := range c.did {
			e.EventID, e.DistinctID, e.OccurTime = uuid.NewString(), e.DistinctID+own, e.OccurTime.Add(time.Duration(i)*time.Second)
			for n := range 1 + c.copies {
				if n == len(inserts) {
					inserts = append(inserts, nil)
				}
				inserts[n] = append(inserts[n], e)
			}
		}
		if c.signedIn != "" {
			identify(t, ch, id, "ada"+own, c.signedIn+own)
		}
	}
	for _, events := range inserts {
		insert(t, ch, id, events)
	}
	return id
}

func readScenes(t *testing.T, scenes []scene, ideas []stored, w window, words ...string) counted {
	t.Helper()
	ch := newClickHouse(t)
	id := stage(t, ch, scenes)
	read, n := reads(insights.NewExecutor(ch)).see(t, id, ideas, w)
	agree(t, read, n)
	for i, c := range scenes {
		t.Run(c.name, func(t *testing.T) {
			theirs := read
			theirs.arrivals = nil
			for _, a := range read.arrivals {
				if a.at.Second() == i {
					theirs.arrivals = append(theirs.arrivals, a)
				}
			}
			if got := inWords(theirs, words...); !slices.Equal(got, c.want) {
				t.Errorf("read %q, want %q", got, c.want)
			}
		})
	}
	return n
}

func TestReadVisits(t *testing.T) {
	ideas := about(does("signup"), does("page_view", is("$pathname", "/pricing")), does("search"), does("screen_view", is("$screenName", "Plans")))
	screen := func(who string, t time.Time, name string) testutil.Event {
		return with(acts(who, t, "screen_view"), "$screenName", name)
	}
	n := readScenes(t, []scene{
		{ // the first one, so that its times stay what they are
			name: "from the window's first day to its last",
			did:  []testutil.Event{sees("ada", at(4, 23, 59), "/"), sees("bo", at(5, 0, 0), "/"), sees("cy", at(19, 23, 59), "/"), sees("dee", at(20, 0, 0), "/")},
			want: []string{"5 00:00", "19 23:59"},
		},
		{
			name: "opens the page, then signs up",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), sees("ada", at(10, 9, 5), "/pricing"), acts("ada", at(10, 9, 10), "signup")},
			want: []string{"10 09:00 pricing reached"},
		},
		{
			name: "landing on the page isn't opening it, and neither is opening it again",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(10, 9, 5), "/"), sees("ada", at(10, 9, 6), "/pricing")},
			want: []string{"10 09:00 landed on pricing"},
		},
		{
			name:   "a landing that is stored twice",
			did:    []testutil.Event{sees("ada", at(10, 9, 0), "/pricing")},
			copies: 1,
			want:   []string{"10 09:00 landed on pricing"},
		},
		{
			name: "nothing after signing up counts",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 10), "signup"), sees("ada", at(10, 9, 20), "/pricing")},
			want: []string{"10 09:00 reached"},
		},
		{
			name:     "signs up under another id",
			did:      []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "search"), acts("ada@example.com", at(10, 9, 10), "signup")},
			signedIn: "ada@example.com",
			want:     []string{"10 09:00 search reached"},
		},
		{
			name: "a visit past midnight is two",
			did:  []testutil.Event{sees("ada", at(10, 23, 59), "/"), sees("ada", at(11, 0, 1), "/pricing"), acts("ada", at(11, 0, 2), "signup")},
			want: []string{"10 23:59", "11 00:01 again landed on pricing reached"},
		},
		{
			name: "a visit after signing up on another day is left out",
			did:  []testutil.Event{sees("ada", at(8, 9, 0), "/"), sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 10), "signup"), sees("ada", at(12, 9, 0), "/")},
			want: []string{"8 09:00", "10 09:00 again reached"},
		},
		{
			name: "signed up before the window",
			did:  []testutil.Event{acts("ada", at(-300, 9, 0), "signup"), sees("ada", at(10, 9, 0), "/")},
		},
		{
			name: "signed up earlier on the day",
			did:  []testutil.Event{acts("ada", at(10, 8, 59), "signup"), sees("ada", at(10, 9, 0), "/")},
		},
		{
			name: "signs up in the millisecond of arriving",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 0), "signup")},
			want: []string{"10 09:00 reached"},
		},
		{
			name: "a server's events are no visit",
			did:  []testutil.Event{acts("ada", at(10, 9, 0), "search"), acts("ada", at(10, 9, 10), "signup")},
		},
		{
			name: "without cookies",
			did:  []testutil.Event{sees("cookieless-a", at(10, 9, 0), "/"), acts("cookieless-a", at(10, 9, 10), "signup"), sees("cookieless-b", at(11, 9, 0), "/")},
			want: []string{"10 09:00 reached", "11 09:00"},
		},
		{
			name: "a bot",
			did:  []testutil.Event{with(sees("ada", at(10, 9, 0), "/"), autoprop.PropBot, "true"), acts("ada", at(10, 9, 10), "signup")},
		},
		{
			name: "a page that opened by itself is no visit",
			did:  []testutil.Event{whileAway(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 9, 10), "signup")},
		},
		{
			name: "nor what they landed on",
			did:  []testutil.Event{whileAway(sees("ada", at(10, 8, 0), "/")), sees("ada", at(10, 9, 0), "/pricing"), whileAway(sees("ada", at(10, 9, 5), "/")), acts("ada", at(10, 9, 10), "signup")},
			want: []string{"10 09:00 landed on pricing reached"},
		},
		{
			name: "nor one that they opened",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), whileAway(sees("ada", at(10, 9, 5), "/pricing")), acts("ada", at(10, 9, 10), "signup")},
			want: []string{"10 09:00 reached"},
		},
		{
			name: "opening an app is arriving, and its first screen is the landing",
			did: []testutil.Event{
				acts("ada", at(10, 9, 0), "app_open"), screen("ada", at(10, 9, 1), "Plans"),
				acts("bo", at(10, 10, 0), "app_open"), screen("bo", at(10, 10, 1), "Home"), screen("bo", at(10, 10, 2), "Plans"),
			},
			want: []string{"10 09:00 landed on plans", "10 10:00 plans"},
		},
		{
			name: "the first system that is known, and the first page's source",
			did: []testutil.Event{
				with(sees("ada", at(10, 9, 0), "/"), "$channel", "Email"),
				with(with(sees("ada", at(10, 9, 1), "/"), "$channel", "Direct"), "$os", "Linux"),
				with(acts("ada", at(10, 9, 2), "search"), "$os", "Android"),
			},
			want: []string{"10 09:00 on Linux from Email search"},
		},
	}, ideas, window{at(5, 0, 0), at(20, 0, 0)}, "pricing", "search", "plans")
	if n.cookieless != 2 {
		t.Errorf("%d of them without cookies, want 2", n.cookieless)
	}
}

func TestReadVisitsThatOpenAPage(t *testing.T) {
	readScenes(t, []scene{
		{
			name:   "landing on it isn't reaching it, however often that is stored",
			did:    []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(10, 9, 5), "/")},
			copies: mostCopies - 1,
			want:   []string{"10 09:00"},
		},
		{
			name: "landing on it as an app opens isn't either",
			did:  []testutil.Event{acts("ada", at(10, 9, 0), "app_open"), sees("ada", at(10, 9, 1), "/pricing")},
			want: []string{"10 09:00"},
		},
		{
			name:   "opening it again is, however often the landing is stored",
			did:    []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(10, 9, 6), "/pricing")},
			copies: mostCopies - 1,
			want:   []string{"10 09:00 reached"},
		},
		{
			name: "opening it again is",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), acts("ada", at(10, 9, 5), "search"), sees("ada", at(10, 9, 6), "/pricing")},
			want: []string{"10 09:00 search reached"},
		},
		{
			name: "one that opened by itself isn't reaching it, whenever that was",
			did: []testutil.Event{
				whileAway(sees("ada", at(8, 9, 0), "/pricing")), whileAway(sees("ada", at(8, 9, 1), "/pricing")),
				sees("ada", at(10, 9, 0), "/"), whileAway(sees("ada", at(10, 9, 5), "/pricing")),
			},
			want: []string{"10 09:00"},
		},
		{
			name: "whoever landed on it the day before still counts, and whoever opened it doesn't",
			did: []testutil.Event{
				sees("ada", at(9, 9, 0), "/pricing"), sees("ada", at(10, 9, 0), "/"),
				sees("bo", at(9, 10, 0), "/"), sees("bo", at(9, 10, 1), "/pricing"), sees("bo", at(10, 10, 0), "/"),
			},
			want: []string{"9 09:00", "9 10:00 reached", "10 09:00 again"},
		},
	}, about(does("page_view", is("$pathname", "/pricing")), does("search")), window{at(5, 0, 0), at(20, 0, 0)}, "search")
}

// Opening an app is how somebody arrives in it, so as an outcome it takes another time.
func TestReadVisitsThatOpenTheAppAgain(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{
		acts("ada", at(10, 9, 0), "app_open"), acts("ada", at(10, 9, 1), "search"),
		acts("bo", at(10, 10, 0), "app_open"), acts("bo", at(10, 10, 1), "search"), acts("bo", at(10, 12, 0), "app_open"),
	})
	s := reads(insights.NewExecutor(ch))
	got, _ := s.see(t, id, about(does("app_open"), does("search")), window{at(5, 0, 0), at(20, 0, 0)})
	if want := []string{"10 09:00 search", "10 10:00 search reached"}; !slices.Equal(inWords(got, "search"), want) {
		t.Errorf("visits = %q, want %q", inWords(got, "search"), want)
	}
}

// What comes while somebody is away makes nobody more active. But a payment can be what an idea is meant to lead to, and a push
// can be what it is about. That changes nothing for the ideas that are read with it.
func TestReadWhatCameWhileTheyWereAway(t *testing.T) {
	ch := newClickHouse(t)
	var events []testutil.Event
	for i := range 3 {
		push := with(acts("ada", at(10, 9, 11+i), "notification_received"), "$os", "Android")
		events = append(events, push, whileAway(acts("ada", at(10, 9, 11+i), "report_mailed")))
	}
	events = append(events, sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 25), "search"), acts("ada", at(10, 9, 29), "payment_succeeded"))
	id := project(t, ch, events)
	s := reads(insights.NewExecutor(ch))
	for _, c := range []struct {
		name  string
		ideas []stored
		want  string
	}{
		{"beside none about it", about(does("payment_succeeded"), does("search")), "10 09:00 search reached"},
		{"beside one about it", about(does("payment_succeeded"), does("search"), does("notification_received")), "10 09:00 search push reached"},
	} {
		got, n := s.see(t, id, c.ideas, window{at(5, 0, 0), at(20, 0, 0)})
		agree(t, got, n)
		if words := inWords(got, "search", "push"); !slices.Equal(words, []string{c.want}) {
			t.Errorf("%s: read %q, want %q", c.name, words, c.want)
			continue
		}
		a := got.arrivals[0]
		if d, _ := a.deed(0); a.path[d.at].at != stateOf(1, 2) || a.chances() != 1 || a.day != 2 {
			t.Errorf("%s: searched in state %d, with %d chances in the %d stretches of that day, want it as the second step, and in the second stretch",
				c.name, a.path[d.at].at, a.chances(), a.day)
		}
		if d, got := a.deed(1); got && (a.path[d.at].at != stateOf(0, 1) || d.waited != 11*minute || !d.came) {
			t.Errorf("%s: got it in state %d, %d ms after the last step, want the first of them 11 minutes after landing", c.name, a.path[d.at].at, d.waited)
		}
		if system := got.groups[a.group].system; system != "" {
			t.Errorf("%s: was on %q that day, want none: that is where the push went", c.name, system)
		}
	}
}

// Everybody lands on some page, so an idea about any page is about the next one, even if that is the same.
func TestReadVisitsThatOpenAnyPage(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{
		sees("ada", at(10, 9, 0), "/"),
		sees("bo", at(10, 10, 0), "/"), sees("bo", at(10, 10, 1), "/pricing"),
		sees("cy", at(10, 11, 0), "/"), sees("cy", at(10, 11, 1), "/"),
	})
	got, n := reads(insights.NewExecutor(ch)).see(t, id, about(does("signup"), does("page_view")), window{at(5, 0, 0), at(20, 0, 0)})
	if want := []string{"10 09:00", "10 10:00 page", "10 11:00 page"}; !slices.Equal(inWords(got, "page"), want) {
		t.Errorf("visits = %q, want %q", inWords(got, "page"), want)
	}
	agree(t, got, n)
}

func TestReadNewPeople(t *testing.T) {
	ideas := about(nil, does("page_view", is("$pathname", "/pricing")), does("search"))
	came := at(10, 9, 0)
	first := sees("ada", came, "/")
	n := readScenes(t, []scene{
		{name: "back after 7 days", did: []testutil.Event{first, sees("ada", came.Add(7*day), "/")}, want: []string{"10 09:00 reached"}},
		{name: "back a millisecond too early", did: []testutil.Event{first, sees("ada", came.Add(7*day-time.Millisecond), "/")}, want: []string{"10 09:00"}},
		{name: "back in the last millisecond", did: []testutil.Event{first, sees("ada", came.Add(14*day-time.Millisecond), "/")}, want: []string{"10 09:00 reached"}},
		{name: "back after 14 days", did: []testutil.Event{first, sees("ada", came.Add(14*day), "/")}, want: []string{"10 09:00"}},
		{name: "an app that is opened again", did: []testutil.Event{acts("ada", came, "app_open"), acts("ada", at(18, 9, 0), "app_open")}, want: []string{"10 09:00 reached"}},
		{
			name: "a server's event isn't coming back",
			did:  []testutil.Event{first, acts("ada", at(18, 9, 0), "renewal")},
			want: []string{"10 09:00"},
		},
		{
			name: "a page that opens by itself isn't either",
			did:  []testutil.Event{first, whileAway(sees("ada", at(18, 9, 0), "/"))},
			want: []string{"10 09:00"},
		},
		{
			name: "nor is it coming for the first time",
			did:  []testutil.Event{whileAway(sees("ada", at(9, 9, 0), "/")), first, sees("ada", at(16, 9, 0), "/")},
			want: []string{"10 09:00"},
		},
		{
			name: "the first day is 24 hours long",
			did:  []testutil.Event{first, acts("ada", came.Add(day-time.Millisecond), "search"), sees("ada", came.Add(day), "/pricing")},
			want: []string{"10 09:00 search"},
		},
		{
			name: "seen before the window",
			did:  []testutil.Event{sees("ada", at(-1, 9, 0), "/"), first},
		},
		{
			name:     "seen before the window under another id",
			did:      []testutil.Event{acts("ada@example.com", at(-1, 9, 0), "purchase"), first},
			signedIn: "ada@example.com",
		},
		{
			name:     "signs up on the first day and comes back under that id",
			did:      []testutil.Event{first, acts("ada@example.com", came.Add(time.Hour), "search"), sees("ada@example.com", at(18, 9, 0), "/")},
			signedIn: "ada@example.com",
			want:     []string{"10 09:00 search reached"},
		},
		{
			name: "a server knew them an hour before they came",
			did:  []testutil.Event{acts("ada", came.Add(-time.Hour), "search"), first},
			want: []string{"10 09:00"},
		},
		{
			name: "only a server knows them",
			did:  []testutil.Event{acts("ada", came, "search"), acts("ada", at(18, 9, 0), "search")},
		},
		{
			name: "comes once the window is over",
			did:  []testutil.Event{acts("ada", at(14, 9, 0), "search"), sees("ada", at(16, 9, 0), "/")},
		},
		{
			name: "without cookies",
			did:  []testutil.Event{sees("cookieless-a", at(10, 9, 0), "/"), sees("cookieless-a", at(10, 9, 5), "/pricing"), sees("cookieless-b", at(11, 9, 0), "/"), sees("cookieless-c", at(16, 9, 0), "/"), whileAway(sees("cookieless-d", at(12, 9, 0), "/"))},
		},
		{name: "a bot", did: []testutil.Event{with(sees("ada", came, "/"), autoprop.PropBot, "true")}},
	}, ideas, window{at(1, 0, 0), at(15, 0, 0)}, "pricing", "search")
	if n.cookieless != 2 {
		t.Errorf("%d without cookies beside them, want 2", n.cookieless)
	}
}

// A visit lasts until the project's midnight.
func TestReadVisitsByTheProjectsDays(t *testing.T) {
	ideas, w := about(does("signup"), does("page_view", is("$pathname", "/pricing"))), window{inIndia(5, 0, 0), inIndia(20, 0, 0)}
	n := readScenes(t, []scene{
		{ // the first one, so that its times stay what they are
			name: "from the window's first day to its last",
			did:  []testutil.Event{sees("ada", inIndia(4, 23, 59), "/"), sees("bo", inIndia(5, 0, 0), "/"), sees("cy", inIndia(19, 23, 59), "/"), sees("dee", inIndia(20, 0, 0), "/")},
			want: []string{"5 00:00", "19 23:59"},
		},
		{
			name: "a visit past midnight is two",
			did:  []testutil.Event{sees("ada", inIndia(10, 23, 59), "/"), sees("ada", inIndia(11, 0, 1), "/pricing"), acts("ada", inIndia(11, 0, 2), "signup")},
			want: []string{"10 23:59", "11 00:01 again landed on pricing reached"},
		},
		{
			name: "a visit past midnight in UTC is one",
			did:  []testutil.Event{sees("ada", inIndia(10, 5, 29), "/"), sees("ada", inIndia(10, 5, 31), "/pricing"), acts("ada", inIndia(10, 5, 32), "signup")},
			want: []string{"10 05:29 pricing reached"},
		},
		{
			name: "without cookies, a visit past midnight is two as well",
			did:  []testutil.Event{sees("cookieless-a", inIndia(10, 23, 59), "/"), sees("cookieless-a", inIndia(11, 0, 1), "/")},
			want: []string{"10 23:59", "11 00:01 again"},
		},
	}, ideas, w, "pricing")
	if n.cookieless != 2 {
		t.Errorf("%d visits without cookies, want 2", n.cookieless)
	}
}

// Who had come before and in which month somebody came go by the project's clock too.
func TestReadGroupsByTheProjectsDays(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{
		acts("ada", inIndia(10, 1, 0), "purchase"), sees("ada", inIndia(10, 9, 0), "/"), // on two days in UTC
		acts("bo", inIndia(11, 9, 0), "purchase"), sees("bo", inIndia(12, 1, 0), "/"), // on one day in UTC
		sees("cy", inIndia(32, 1, 0), "/"), // still in March in UTC
	})
	c, _ := reads(insights.NewExecutor(ch)).see(t, id, about(does("signup"), does("search")), window{inIndia(5, 0, 0), inIndia(40, 0, 0)})
	got := map[string]group{}
	for _, a := range c.arrivals {
		got[a.at.Format("2 15:04")] = c.groups[a.group]
	}
	want := map[string]group{
		"10 09:00": {month: "2026-03", visitor: firstTime}, "12 01:00": {month: "2026-03", visitor: cameBefore},
		"1 01:00": {month: "2026-04", visitor: firstTime},
	}
	if !maps.Equal(got, want) {
		t.Errorf("by when they came they are in the groups %+v, want %+v", got, want)
	}
}

// Whoever comes without cookies has another id from midnight UTC on, whatever the project's zone. So one id is one visitor,
// also when they stay past the project's midnight.
func TestReadNewPeopleWithoutCookiesPastMidnight(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{sees("cookieless-a", inIndia(10, 23, 59), "/"), sees("cookieless-a", inIndia(11, 0, 1), "/")})
	if _, n := reads(insights.NewExecutor(ch)).see(t, id, about(nil, does("search")), window{inIndia(5, 0, 0), inIndia(20, 0, 0)}); n.cookieless != 1 {
		t.Errorf("%d without cookies, want one", n.cookieless)
	}
}

// Not every day has 24 hours, and not every one begins at midnight. ClickHouse has to know a day's end as Go does.
func TestReadVisitsOnOddDays(t *testing.T) {
	ch := newClickHouse(t)
	for name, c := range map[string]struct {
		zone  string
		year  int
		month time.Month
		day   int
		hours float64
	}{
		"23 hours":                        {"America/New_York", 2026, time.March, 8, 23},
		"25 hours":                        {"America/New_York", 2026, time.November, 1, 25},
		"half an hour more":               {"Australia/Lord_Howe", 2026, time.April, 5, 24.5},
		"the next one has no midnight":    {"America/Santiago", 2026, time.September, 5, 24},
		"it has no midnight itself":       {"America/Santiago", 2026, time.September, 6, 23},
		"the next one has two midnights":  {"America/Havana", 2025, time.November, 1, 24},
		"it has two midnights itself":     {"America/Havana", 2025, time.November, 2, 25},
		"a quarter of an hour beside UTC": {"Asia/Kathmandu", 2026, time.March, 8, 24},
	} {
		t.Run(name, func(t *testing.T) {
			loc, err := time.LoadLocation(c.zone)
			if err != nil {
				t.Fatal(err)
			}
			begins, ends := tzx.DayStart(loc, c.year, c.month, c.day), tzx.DayStart(loc, c.year, c.month, c.day+1)
			if got := ends.Sub(begins).Hours(); got != c.hours {
				t.Fatalf("the day has %v hours, want %v", got, c.hours)
			}
			id := project(t, ch, []testutil.Event{
				sees("early", begins.Add(-time.Millisecond), "/"), acts("early", begins, "signup"),
				sees("ada", begins, "/"), acts("ada", ends.Add(-time.Millisecond), "signup"),
				sees("bo", begins.Add(time.Millisecond), "/"), acts("bo", ends, "signup"),
			})
			got, _ := reads(insights.NewExecutor(ch)).see(t, id, about(does("signup"), does("search")), window{begins.Add(-time.Hour), ends.Add(time.Hour)})
			var reached []bool
			for _, a := range got.arrivals {
				reached = append(reached, a.reached)
			}
			if want := []bool{false, true, false}; !slices.Equal(reached, want) {
				t.Errorf("who signed up on the day they came: %v, want %v, since a millisecond decides", reached, want)
			}
		})
	}
}

// Only so many steps of a day are read, and as many of the things that came while somebody was away. Copies of them take nobody's
// place, and what came takes none of the steps', or an idea about a push would change what another one says.
func TestReadALongDay(t *testing.T) {
	ch := newClickHouse(t)
	var events []testutil.Event
	many := func(n int, e func(when time.Time) testutil.Event) {
		for i := range n { // two at a time, which aren't copies of each other
			events = append(events, e(at(10, 9, 1).Add(time.Duration(i/2)*time.Second)))
		}
	}
	scrolls := func(who string) func(time.Time) testutil.Event {
		return func(when time.Time) testutil.Event { return acts(who, when, "scrolled") }
	}
	gets := func(who, about string) func(time.Time) testutil.Event {
		return func(when time.Time) testutil.Event {
			e := acts(who, when, "notification_received")
			e.Custom = map[string]string{"about": about}
			return e
		}
	}
	for _, who := range []string{"ada", "bo", "cy", "dee", "eve"} {
		events = append(events, sees(who, at(10, 9, 0), "/"), acts(who, at(10, 10, 0), "search"))
	}
	many(mostSteps-2, scrolls("ada"))
	many(mostSteps-1, scrolls("bo"))
	many(mostSteps-2, scrolls("cy"))
	many(mostSteps, gets("cy", "a sale"))
	many(mostSteps-1, gets("dee", "a sale"))
	many(mostSteps, gets("eve", "a sale"))
	for _, who := range []string{"dee", "eve"} {
		events = append(events, gets(who, "an answer")(at(10, 9, 30)))
	}
	events = append(events, whileAway(acts("dee", at(10, 9, 20), "report_mailed"))) // no idea is about it, so it takes no place
	id := project(t, ch, events)
	for range 2 {
		insert(t, ch, id, events)
	}
	ideas := about(does("signup"), does("search"), does("notification_received", is("about", "an answer")))
	c, _ := reads(insights.NewExecutor(ch)).see(t, id, ideas, window{at(5, 0, 0), at(20, 0, 0)})
	got := inWords(c, "search", "answer")
	slices.Sort(got)
	want := []string{
		"10 09:00",               // bo searches a step later than the last that counts
		"10 09:00 search",        // ada as the last one
		"10 09:00 search",        // cy as well, whatever they got
		"10 09:00 search",        // eve got the answer after as many other pushes as are read
		"10 09:00 search answer", // dee got it as the last of those
	}
	if !slices.Equal(got, want) {
		t.Errorf("visits = %q, want %q", got, want)
	}
	// bo was there for an hour after the last step that counts, and not for the rest of the day.
	if want := (time.Hour - time.Minute - (mostSteps-2)/2*time.Second).Milliseconds(); !slices.ContainsFunc(c.arrivals, func(a arrival) bool {
		return len(a.deeds) == 0 && int64(a.path[len(a.path)-1].waited) == want
	}) {
		t.Errorf("nobody waited for %d ms after the last step that counts", want)
	}
}

// The query says in bits what somebody did, and walk goes through their steps. Both have to say the same, also on days that
// nobody would write a test about: several events in one millisecond, some stored up to three times, a server's among them,
// and as many steps as are read.
func TestReadRandomDays(t *testing.T) {
	ch := newClickHouse(t)
	source := rand.NewChaCha8([32]byte{1})
	r := rand.New(source)
	stored := make([][]testutil.Event, 3) // the events, and further copies of some
	store := func(e testutil.Event) {
		e.EventID = uuid.Must(uuid.NewRandomFromReader(source)).String()
		for copies := range stored {
			if copies == 0 || r.IntN(4) == 0 {
				stored[copies] = append(stored[copies], e)
			}
		}
	}
	for i := range 700 {
		who := fmt.Sprintf("visitor-%d", i)
		days, steps := []int{10, 11, 18}, 1+r.IntN(12)
		if i%50 == 0 {
			days, steps = days[:1], mostSteps-1
			store(acts(who, at(10, 9, 1), "search")) // the last step
		}
		for range steps {
			when := at(days[r.IntN(len(days))], 9, 0).Add(time.Duration(r.IntN(20)) * time.Millisecond)
			e := acts(who, when, "signup")
			switch r.IntN(5) {
			case 0:
				e = sees(who, when, []string{"/", "/pricing"}[r.IntN(2)])
			case 1:
				e = with(acts(who, when, "screen_view"), "$screenName", []string{"Home", "Plans"}[r.IntN(2)])
			case 2:
				e = acts(who, when, "app_open")
			case 3:
				e = plays(who, when, []string{"one", "two"}[r.IntN(2)])
			}
			store(e)
		}
	}
	id := project(t, ch, stored[0])
	insert(t, ch, id, stored[1])
	insert(t, ch, id, stored[2])
	pricing, plans, one := does("page_view", is("$pathname", "/pricing")), does("screen_view", is("$screenName", "Plans")), does("play", is("title", "one"))
	s := reads(insights.NewExecutor(ch))
	for name, outcome := range map[string]*commonv1.EventFilter{
		"coming back": nil, "signing up": does("signup"), "opening the app": does("app_open"), "a page": pricing, "any page": does("page_view"),
	} {
		t.Run(name, func(t *testing.T) {
			ideas := about(outcome, pricing, does("page_view"), plans, does("app_open"), one, does("play"), does("search"))
			got, n := s.see(t, id, ideas, window{at(5, 0, 0), at(20, 0, 0)})
			if n.came.reached < 100 || n.came.not < 100 {
				t.Errorf("%v came, too few to say anything", n.came)
			}
			agree(t, got, n)
		})
	}
}

// New people reach many outcomes more often, so a step that only they take would look good.
func TestReadWhoHadComeBefore(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{
		sees("ada", at(10, 9, 0), "/"), sees("ada", at(10, 23, 0), "/"), sees("ada", at(11, 9, 0), "/"),
		sees("bo", at(2, 9, 0), "/"), sees("bo", at(12, 9, 0), "/"), // before the window
		sees("cy", at(3, 9, 0), "/"), sees("cy@example.com", at(13, 9, 0), "/"), // under another id
		acts("dee", at(14, 8, 0), "purchase"), sees("dee", at(14, 9, 0), "/"),
		sees("cookieless-a", at(15, 9, 0), "/"),
	})
	identify(t, ch, id, "cy", "cy@example.com")
	s := reads(insights.NewExecutor(ch))
	for name, c := range map[string]struct {
		outcome *commonv1.EventFilter
		want    map[string]visitor
	}{
		"visits":     {does("signup"), map[string]visitor{"10": firstTime, "11": cameBefore, "12": cameBefore, "13": cameBefore, "14": firstTime, "15": unknowable}},
		"new people": {nil, map[string]visitor{"10": firstTime, "14": firstTime}},
	} {
		read, _ := s.see(t, id, about(c.outcome, does("search")), window{at(5, 0, 0), at(20, 0, 0)})
		got := map[string]visitor{}
		for _, a := range read.arrivals {
			got[a.at.Format("2")] = read.groups[a.group].visitor
		}
		if !maps.Equal(got, c.want) {
			t.Errorf("%s: by the day they came %v, want %v", name, got, c.want)
		}
	}
}

// Whom an idea with filters is compared with.
func TestReadOthersOfItsKind(t *testing.T) {
	ch := newClickHouse(t)
	push := func(who string, t time.Time, about string) testutil.Event {
		e := acts(who, t, "notification_received")
		e.Custom = map[string]string{"about": about}
		return e
	}
	docsTwice := sees("ada", at(10, 9, 1), "/docs")
	id := project(t, ch, []testutil.Event{
		sees("ada", at(10, 9, 0), "/"), docsTwice, docsTwice, sees("ada", at(10, 9, 2), "/pricing"), sees("ada", at(10, 9, 3), "/faq"),
		sees("bo", at(11, 9, 0), "/pricing"), sees("bo", at(11, 9, 1), "/docs"),
		sees("cy", at(12, 9, 0), "/"), acts("cy", at(12, 9, 1), "search"),
		sees("dee", at(13, 9, 0), "/"), sees("dee", at(13, 9, 1), "/docs"),
		sees("eve", at(14, 9, 0), "/"), plays("eve", at(14, 9, 1), "that one"), plays("eve", at(14, 9, 2), "another one"), plays("eve", at(14, 9, 3), "this one"),
		sees("flo", at(15, 9, 0), "/"), plays("flo", at(15, 9, 1), "another one"), acts("flo", at(15, 9, 2), "signup"), plays("flo", at(15, 9, 3), "that one"),
		sees("gus", at(16, 9, 0), "/"), push("gus", at(16, 9, 20), "a sale"), push("gus", at(16, 9, 40), "welcome"),
	})
	s := reads(insights.NewExecutor(ch))
	got, n := s.see(t, id, about(does("signup"), does("page_view", is("$pathname", "/pricing")), does("play", is("title", "this one")), does("page_view"), does("play"),
		does("notification_received", is("about", "welcome"))), window{at(5, 0, 0), at(20, 0, 0)})
	type did struct {
		pricing, thisOne, page, play, welcome       bool
		besidePricing, besideThisOne, besideWelcome int
		besidePage, besidePlay, landed              int
	}
	want := map[string]did{
		"10": {pricing: true, besidePricing: 1, page: true},
		"11": {page: true, landed: 1},
		"12": {},
		"13": {page: true, besidePricing: 1},
		"14": {thisOne: true, besideThisOne: 2, play: true},
		"15": {play: true, besideThisOne: 1},
		"16": {welcome: true, besideWelcome: 1},
	}
	for _, a := range got.arrivals {
		does := func(i int) bool { _, ok := a.deed(i); return ok }
		was := did{does(0), does(1), does(2), does(3), does(4), a.beside(0), a.beside(1), a.beside(4), a.beside(2), a.beside(3), int(a.landed)}
		if day := a.at.Format("2"); was != want[day] {
			t.Errorf("who came on the %sth did %+v, want %+v", day, was, want[day])
		}
	}
	// Opening a page: ada, bo and dee. Playing something: eve, and flo, who signed up. Getting a push: gus.
	if want := []side{{0, 3}, {1, 1}, {0, 1}}; !slices.Equal(n.ofKind, want) || !slices.Equal(got.narrowed, []uint64{1 << 0, 1 << 1, 1 << 4}) {
		t.Errorf("%v did something of the kinds of %b, want %v", n.ofKind, got.narrowed, want)
	}
}

// Ideas about one kind of event are compared with the same people, who are read once.
func TestReadSharesTheOthersOfAKind(t *testing.T) {
	ideas := about(does("signup"), does("play", is("title", "one")), does("search"), does("play", is("title", "two")), does("page_view", is("$pathname", "/pricing")))
	q, err := ask("project", ideas, window{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint64{1<<0 | 1<<2, 1 << 3}; !slices.Equal(q.kinds, []string{"play", "page_view"}) || !slices.Equal(q.narrowed, want) {
		t.Errorf("the kinds are %q with the ideas %b, want play and page_view with %b", q.kinds, q.narrowed, want)
	}
}

// The people of all tests on a server have to fit into its memory, so a test waits until there is room.
func TestReadWaitsForRoom(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{sees("ada", at(10, 9, 0), "/"), sees("bo", at(11, 9, 0), "/")})
	s := reads(insights.NewExecutor(ch))
	ideas, w := about(does("signup"), does("search")), window{at(5, 0, 0), at(20, 0, 0)}
	const needed = 11 // for two people, and for those who may come before they are read
	if err := s.room.Acquire(t.Context(), mostRead-needed+1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	see := func(crowd, counted) {
		t.Errorf("they were read into room for %d, want them to wait for %d", needed-1, needed)
	}
	if err := s.read(ctx, id, ideas, w, see); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("read = %v, want the end of its time", err)
	}
	s.room.Release(1)
	if err := s.read(t.Context(), id, ideas, w, func(c crowd, _ counted) {
		if len(c.arrivals) != 2 || s.room.TryAcquire(1) {
			t.Errorf("read %d people, and there is still room", len(c.arrivals))
		}
	}); err != nil {
		t.Error(err)
	}
	if !s.room.TryAcquire(needed) {
		t.Error("the room of a test that is over is still taken")
	}
}

// later is a reader before whose second query something happens.
type later struct {
	reader
	asked   int
	happens func()
}

func (l *later) EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	if l.asked++; l.asked == 2 {
		l.happens()
	}
	return l.reader.EachRow(ctx, what, projectID, sql, args, scan)
}

// Late events can bring a few more people than were counted, and an import can bring many, for whom there is no room.
func TestReadPeopleWhoCameMeanwhile(t *testing.T) {
	ch := newClickHouse(t)
	came := func(n int) []testutil.Event {
		var events []testutil.Event
		for i := range n {
			events = append(events, sees(uuid.NewString(), at(10, 9, i%60), "/"))
		}
		return events
	}
	for _, c := range []struct {
		more int
		fits bool
	}{{3, true}, {200, false}} {
		id := project(t, ch, came(10))
		s := reads(&later{reader: insights.NewExecutor(ch), happens: func() { insert(t, ch, id, came(c.more)) }})
		var read int
		see := func(c crowd, _ counted) { read = len(c.arrivals) }
		err := s.read(t.Context(), id, about(does("signup"), does("search")), window{at(5, 0, 0), at(20, 0, 0)}, see)
		if c.fits && (err != nil || read != 10+c.more) || !c.fits && (err == nil || read != 0) {
			t.Errorf("%d more than were counted: read %d, %v, want it to fail: %t", c.more, read, err, !c.fits)
		}
		if !s.room.TryAcquire(mostRead) {
			t.Errorf("%d more than were counted: their room is still taken", c.more)
		}
	}
}

// Who is in a sample goes by who they are, so nobody comes and goes from night to night, and everybody who did something
// rare is in it.
func TestReadASample(t *testing.T) {
	ch := newClickHouse(t)
	var events []testutil.Event
	for i := range 3000 {
		who, came := fmt.Sprint("visitor ", i), at(6+i%10, i%23, i%60)
		events = append(events, sees(who, came, "/"))
		if i%20 == 0 {
			events = append(events, acts(who, came.Add(time.Minute), "search"))
		}
		if i%7 == 0 {
			events = append(events, plays(who, came.Add(time.Minute), "other"))
		}
		if i%3 == 0 {
			events = append(events, acts(who, came.Add(2*time.Minute), "signup"))
		}
	}
	id := project(t, ch, events)
	s := reads(insights.NewExecutor(ch))
	ideas := about(does("signup"), does("search"), does("play", is("title", "this one")))
	everybody, _ := s.see(t, id, ideas, window{at(5, 0, 0), at(20, 0, 0)})
	if len(everybody.arrivals) != 3000 {
		t.Fatalf("read %d visits, want all 3,000", len(everybody.arrivals))
	}
	q, err := ask(id, ideas, window{at(5, 0, 0), at(21, 0, 0)}) // the next night
	if err != nil {
		t.Fatal(err)
	}
	thin := rates{whoever: side{300_000, 99_999.5}, did: []side{{all, 500_000}, {}}, ofKind: []side{{600_000, 700_000}}}
	got, err := s.arrivals(t.Context(), q, thin, len(everybody.arrivals))
	if err != nil {
		t.Fatal(err)
	}
	var want []time.Time
	var draws float64
	for _, a := range everybody.arrivals {
		draws += a.draw / 3000
		_, did := a.deed(0)
		if a.draw < thin.whoever.of(a.reached) || did && a.draw < thin.did[0].of(a.reached) || a.beside(1) > 0 && a.draw < thin.ofKind[0].of(a.reached) {
			want = append(want, a.at)
		}
	}
	var came []time.Time
	for _, a := range got.arrivals {
		came = append(came, a.at)
	}
	if !slices.EqualFunc(came, want, time.Time.Equal) {
		t.Errorf("the sample has %d visits, want these %d", len(came), len(want))
	}
	if math.Abs(draws/all-0.5) > 0.03 {
		t.Errorf("the draws are %.0f on average, want about half a million", draws)
	}
}

func TestCountingFrom(t *testing.T) {
	ch := newClickHouse(t)
	s := reads(insights.NewExecutor(ch))
	// n visitors come at t, whose ids start with prefix.
	visitors := func(prefix string, n int, t time.Time) []testutil.Event {
		var out []testutil.Event
		for i := range n {
			out = append(out, sees(fmt.Sprint(prefix, i), t, "/"))
		}
		return out
	}
	for _, c := range []struct {
		name string
		did  []testutil.Event
		want time.Time
	}{
		{"28 days after the first ones came", visitors("v", 5, at(2, 9, 0)), at(30, 9, 0)},
		{"2 of 200 tried it out earlier", append(visitors("us", 2, at(-60, 9, 0)), visitors("v", 198, at(2, 9, 0))...), at(30, 9, 0)},
		{"3 of 200 came earlier", append(visitors("us", 3, at(-60, 9, 0)), visitors("v", 197, at(2, 9, 0))...), at(-32, 9, 0)},
		{"everybody comes without cookies, and a server has ids", append(visitors("cookieless-", 5, at(2, 9, 0)), acts("ada", at(2, 9, 0), "purchase")), time.Time{}},
		{"nobody came for over a year", visitors("v", 5, at(-400, 9, 0)), time.Time{}},
		{"only a page opened by itself", []testutil.Event{whileAway(sees("v", at(2, 9, 0), "/"))}, time.Time{}},
		{"nobody came", nil, time.Time{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, err := s.countingFrom(t.Context(), project(t, ch, c.did), at(40, 0, 0)); err != nil || !got.Equal(c.want) {
				t.Errorf("counting from %v, %v, want %v", got, err, c.want)
			}
		})
	}
}

// ClickHouse takes no query of more than 256 KiB, so ideas with long filters are read in several.
func TestReadLongIdeas(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 1), "signup")})
	s := reads(insights.NewExecutor(ch))
	long := func(kind string) *commonv1.EventFilter {
		var filters []*commonv1.PropertyFilter
		for i := range 38 {
			property, value := fmt.Sprintf("%s-%0*d", kind, 150, i), "1"
			filters = append(filters, commonv1.PropertyFilter_builder{
				Property: &property, Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(), Value: &value,
			}.Build())
		}
		return does(kind, filters...)
	}
	for name, events := range map[string][]*commonv1.EventFilter{
		"short": slices.Repeat([]*commonv1.EventFilter{does("search")}, 2*mostIdeas+1),
		"long":  slices.Repeat([]*commonv1.EventFilter{long("purchase")}, mostIdeas),
	} {
		ideas := about(long("signup"), events...)
		parts := batches(id, ideas)
		if len(parts) < 3 {
			t.Errorf("%d %s ideas are read in %d queries, want at least 3", len(ideas), name, len(parts))
		}
		if !slices.EqualFunc(slices.Concat(parts...), ideas, func(a, b stored) bool { return a.tries == b.tries }) {
			t.Errorf("the queries for %d %s ideas have others, or have them in another order", len(ideas), name)
		}
		// The ideas are all alike, so the query with the most of them is the longest.
		most := slices.MaxFunc(parts, func(a, b []stored) int { return cmp.Compare(len(a), len(b)) })
		if c, _ := s.see(t, id, most, window{at(5, 0, 0), at(20, 0, 0)}); len(c.arrivals) != 1 {
			t.Errorf("read %d %s ideas: %d visits, want one", len(most), name, len(c.arrivals))
		}
	}
}

// One idea that a query can't ask about, as with an operator of a newer version, must not keep the others from being tested.
func TestAnIdeaThatCannotBeReadIsAlone(t *testing.T) {
	unknown := does("search", filter("words", commonv1.FilterOperator_FILTER_OPERATOR_UNSPECIFIED, "2"))
	parts := batches("p", about(nil, does("a"), does("b"), unknown, does("c"), does("d")))
	var sizes []int
	for _, part := range parts {
		sizes = append(sizes, len(part))
	}
	if !slices.Equal(sizes, []int{2, 1, 2}) {
		t.Errorf("the queries hold %v ideas, want 2, 1 and 2", sizes)
	}
}

// brokenReader answers every query with err.
type brokenReader struct{ err error }

func (r brokenReader) EachRow(context.Context, string, string, string, []any, func(driver.Rows) error) error {
	return r.err
}

// Whoever asked must hear which limit a query hit, and what to do about it.
func TestReadPassesLimitsOn(t *testing.T) {
	want := &insights.LimitError{Message: "too slow"}
	s := reads(brokenReader{want})
	for _, outcome := range []*commonv1.EventFilter{nil, does("signup")} {
		see := func(crowd, counted) { t.Error("people were seen without an answer") }
		if err := s.read(t.Context(), "p", about(outcome, does("search")), window{at(5, 0, 0), at(20, 0, 0)}, see); !errors.Is(err, want) {
			t.Errorf("read = %v, want %v", err, want)
		}
	}
	if _, err := s.countingFrom(t.Context(), "p", at(20, 0, 0)); !errors.Is(err, want) {
		t.Errorf("countingFrom = %v, want %v", err, want)
	}
}
