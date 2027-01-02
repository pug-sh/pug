package ideas

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// shows is a Journeys that reads from ch.
func shows(ch driver.Conn) *Journeys {
	return NewJourneys(reads(insights.NewExecutor(ch)), profiles.NewService(nil, ch))
}

// everybody is the people of all pages.
func (j *Journeys) everybody(t *testing.T, project string, outcome *ideasv1.Outcome, now time.Time) []*ideasv1.Journey {
	t.Helper()
	var everybody []*ideasv1.Journey
	for token := ""; ; {
		page, next, err := j.List(t.Context(), project, now.Location().String(), outcome, 20, token, now)
		if err != nil {
			t.Fatal(err)
		}
		everybody = append(everybody, page...)
		if next == "" {
			return everybody
		}
		token = next
	}
}

// who is somebody's id as the tests have it.
func who(j *ideasv1.Journey) string {
	return cmp.Or(j.GetProfile().GetExternalId(), j.GetProfile().GetId())
}

// story says when somebody came, whether it is known on which visit, on how many days they came again or how long they took,
// and what they did.
func story(j *ideasv1.Journey) string {
	words := []string{j.GetStartTime().AsTime().Format("2 15:04")}
	if j.GetSessionId() == "" {
		words = append(words, "on no visit")
	}
	if j.GetReturnDayCount() != 0 {
		words = append(words, fmt.Sprint("back on ", j.GetReturnDayCount()))
	}
	if j.HasOutcomeTime() {
		words = append(words, fmt.Sprint("after ", j.GetOutcomeTime().AsTime().Sub(j.GetStartTime().AsTime())))
	}
	return strings.Join(append(words, told(j.GetSteps())...), ", ")
}

// showScenes checks the stories of each scene's people.
func showScenes(t *testing.T, outcome *ideasv1.Outcome, now time.Time, scenes []scene) {
	t.Helper()
	ch := newClickHouse(t)
	everybody := shows(ch).everybody(t, stage(t, ch, scenes), outcome, now)
	if len(everybody) == mostShown {
		t.Fatal("some scenes may be past the last page")
	}
	for i, c := range scenes {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, j := range everybody {
				if strings.HasSuffix(who(j), fmt.Sprint(" of scene ", i)) {
					got = append(got, story(j))
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("the journeys are %q, want %q", got, c.want)
			}
		})
	}
}

// elsewhere is the event as one of another visit at the same time.
func elsewhere(e testutil.Event) testutil.Event {
	e.SessionID = uuid.NewSHA1(uuid.Nil, []byte(e.SessionID)).String()
	return e
}

// late is the event as one of the visit in the last hour of March 9th, which can go on past midnight.
func late(e testutil.Event) testutil.Event {
	e.SessionID = visitAt(at(9, 23, 0))
	return e
}

// says is an event with a property of the project's own, or one that an SDK sends as such.
func says(e testutil.Event, property, value string) testutil.Event {
	e.Custom = map[string]string{property: value}
	return e
}

func TestWhoCameBack(t *testing.T) {
	back := sees("ada", at(18, 12, 0), "/")
	showScenes(t, comesBack(), at(30, 12, 0), []scene{
		{
			name: "on two days of the second week and a later one",
			did: []testutil.Event{
				sees("ada", at(1, 9, 0), "/"), sees("ada", at(8, 9, 0), "/"), sees("ada", at(8, 10, 0), "/"), sees("ada", at(9, 9, 0), "/"),
				sees("ada", at(20, 9, 0), "/"),
			},
			want: []string{"1 09:00, back on 3"},
		},
		{
			name: "24 hours later",
			did:  []testutil.Event{sees("ada", at(25, 9, 0), "/"), sees("ada", at(26, 9, 0), "/")},
			want: []string{"25 09:00, back on 1"},
		},
		{
			name: "twice on the next day, once of it 24 hours later",
			did:  []testutil.Event{sees("ada", at(25, 12, 0), "/"), sees("ada", at(26, 9, 0), "/"), sees("ada", at(26, 13, 0), "/")},
			want: []string{"25 12:00, back on 1"},
		},
		{
			name: "a minute too early for that",
			did:  []testutil.Event{sees("ada", at(25, 9, 0), "/"), sees("ada", at(26, 8, 59), "/")},
		},
		{
			name: "first here within the 90 days",
			did:  []testutil.Event{sees("ada", at(-60, 0, 0), "/"), back},
			want: []string{"30 00:00, back on 1"}, // of December
		},
		{
			name: "first here before them",
			did:  []testutil.Event{sees("ada", at(-61, 23, 58), "/"), back},
		},
		{
			name: "a server knew them before the 90 days",
			did:  []testutil.Event{acts("ada", at(-61, 9, 0), "signup"), sees("ada", at(10, 9, 0), "/"), back},
		},
		{
			name: "a server knew them first",
			did:  []testutil.Event{acts("ada", at(9, 9, 0), "signup"), sees("ada", at(10, 9, 0), "/"), sees("ada", at(11, 8, 59), "/"), back},
			want: []string{"10 09:00, back on 1"},
		},
		{
			name: "only a server's event later",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(18, 9, 0), "account_imported")},
		},
		{
			name: "a page that opened by itself later",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), with(sees("ada", at(18, 9, 0), "/"), autoprop.PropPassive, "true")},
		},
		{
			name: "a bot later",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), with(sees("ada", at(18, 9, 0), "/"), autoprop.PropBot, "true")},
		},
		{
			name:     "under another id",
			did:      []testutil.Event{sees("ada", at(10, 9, 0), "/"), sees("ada@example.com", at(18, 9, 0), "/")},
			signedIn: "ada@example.com",
			want:     []string{"10 09:00, back on 1"},
		},
		{
			name: "opening an app again",
			did:  []testutil.Event{acts("ada", at(10, 9, 0), "app_open"), acts("ada", at(18, 9, 0), "app_open")},
			want: []string{"10 09:00, back on 1"},
		},
	})
}

func TestFirstDays(t *testing.T) {
	back := sees("ada", at(18, 12, 0), "/")
	screen := func(t time.Time, property, name string) testutil.Event {
		return says(acts("ada", t, "screen_view"), property, name)
	}
	press := func(t time.Time, text string) testutil.Event { return says(acts("ada", t, "click"), "text", text) }
	on := func(e testutil.Event, property, value string) testutil.Event {
		e.Custom[property] = value
		return e
	}
	showScenes(t, comesBack(), at(30, 12, 0), []scene{
		{
			name: "only what they did on that visit",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), sees("ada", at(10, 12, 0), "/"),
				acts("ada", at(10, 12, 5), "add_to_cart"), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "only the first of two visits at once, as with two devices",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), elsewhere(sees("ada", at(10, 9, 1), "/")), elsewhere(acts("ada", at(10, 9, 2), "add_to_cart")),
				acts("ada", at(10, 9, 5), "product_viewed"), elsewhere(acts("ada", at(10, 9, 6), "search")), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "only the one with their first page, where something else came on another in that moment",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), elsewhere(acts("ada", at(10, 9, 0), "search")), acts("ada", at(10, 9, 5), "product_viewed"),
				elsewhere(acts("ada", at(10, 9, 6), "add_to_cart")), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "only the one with their first page, the other way around",
			did: []testutil.Event{
				elsewhere(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 9, 0), "search"), elsewhere(acts("ada", at(10, 9, 5), "product_viewed")),
				acts("ada", at(10, 9, 6), "add_to_cart"), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "what a server sent during that visit",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), unseen(acts("ada", at(10, 9, 5), "coupon_applied")), acts("ada", at(10, 9, 10), "product_viewed"),
				unseen(acts("ada", at(10, 9, 15), "account_imported")), back,
			},
			want: []string{"10 09:00, back on 1, coupon_applied, product_viewed"},
		},
		{
			name: "what a server sent in the moment they came",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), unseen(acts("ada", at(10, 9, 0), "greeted")), acts("ada", at(10, 12, 0), "add_to_cart"), back,
			},
			want: []string{"10 09:00, back on 1, greeted"},
		},
		{
			name: "within 24 hours where it isn't known which visit was the first",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 12, 0), "product_viewed"), acts("ada", at(10, 15, 0), "add_to_cart"), back,
			},
			want: []string{"10 09:00, on no visit, back on 1, product_viewed, add_to_cart"},
		},
		{
			name: "within 24 hours where a server sent their first page in the moment of something else",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 9, 0), "product_viewed"), sees("ada", at(10, 15, 0), "/"),
				acts("ada", at(10, 15, 0), "add_to_cart"), back,
			},
			want: []string{"10 09:00, on no visit, back on 1, product_viewed, add_to_cart"},
		},
		{
			name: "within 24 hours where a server sends the pages",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), unseen(acts("ada", at(11, 8, 59), "add_to_cart")), unseen(acts("ada", at(11, 9, 0), "purchase")), back,
			},
			want: []string{"10 09:00, on no visit, back on 1, add_to_cart"},
		},
		{
			name: "only that visit, where a server sends the pages later on",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 12, 0), "add_to_cart"), unseen(back),
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "nothing from before they came",
			did: []testutil.Event{
				acts("ada", at(10, 8, 59), "signup"), sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "in the millisecond they came",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), acts("ada", at(10, 9, 0), "product_viewed"), back},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "under two ids",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada@example.com", at(10, 9, 10), "product_viewed"), back,
			},
			signedIn: "ada@example.com",
			want:     []string{"10 09:00, back on 1, product_viewed x2"},
		},
		{
			name:   "stored three times",
			did:    []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), back},
			copies: 2,
			want:   []string{"10 09:00, back on 1, product_viewed"},
		},
		{
			name: "two at once",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 9, 5), "product_viewed"), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed x2"},
		},
		{
			name: "pages with a slash at their end and without",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(10, 9, 5), "/pricing/"), sees("ada", at(10, 9, 6), "/docs/"),
				sees("ada", at(10, 9, 7), "/docs"), sees("ada", at(10, 9, 8), "/"), back,
			},
			want: []string{"10 09:00, back on 1, page_view /docs /docs/ x2"},
		},
		{
			name: "an app's screens",
			did: []testutil.Event{
				acts("ada", at(10, 9, 0), "app_open"), screen(at(10, 9, 1), "screenName", "Home"), screen(at(10, 9, 5), "screenName", "Plans"),
				screen(at(10, 9, 6), "screen_name", "Offers"), screen(at(10, 9, 7), "title", "Help"), back,
			},
			want: []string{"10 09:00, back on 1, screen_view Plans, screen_view Offers"},
		},
		{
			name: "a button, and a text that is none",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), press(at(10, 9, 5), strings.Repeat("\u767b", 40)), press(at(10, 9, 6), strings.Repeat("a", 41)),
				acts("ada", at(10, 9, 7), "click"), back,
			},
			want: []string{"10 09:00, back on 1, click " + strings.Repeat("\u767b", 40)},
		},
		{
			name: "no button of a cookie banner, in any language",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), on(press(at(10, 9, 5), "Alles klar"), "class", "btn cookie-banner__yes"),
				on(press(at(10, 9, 6), "Nur das N\u00f6tigste"), "id", "onetrust-reject-all-handler"), on(press(at(10, 9, 7), "Termin buchen"), "class", "btn btn-primary"), back,
			},
			want: []string{"10 09:00, back on 1, click Termin buchen"},
		},
		{
			name: "what they searched for",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), says(acts("ada", at(10, 9, 5), "search"), "query", "hedgehog"), back},
			want: []string{"10 09:00, back on 1, search hedgehog"},
		},
		{
			name: "nothing that comes by itself or doesn't say what they did",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "video_started"), acts("ada", at(10, 9, 6), "video_play"),
				acts("ada", at(10, 9, 7), "chat_message_received"), acts("ada", at(10, 9, 8), "scroll"), acts("ada", at(10, 9, 9), "video_heartbeat"),
				back,
			},
			want: []string{"10 09:00, back on 1, video_started"},
		},
		{
			name: "nothing that came while they were away, by its kind or by its mark",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 15, 0), "support_ticket_resolved"),
				with(acts("ada", at(10, 16, 0), "report_mailed"), autoprop.PropPassive, "true"), back,
			},
			want: []string{"10 09:00, back on 1, product_viewed"},
		},
	})
}

func TestWhoReachedAnEvent(t *testing.T) {
	showScenes(t, reaches(does("signup")), at(30, 12, 0), []scene{
		{
			name: "with what they did before",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 9, 10), "signup"),
				acts("ada", at(10, 9, 15), "invite_sent"),
			},
			want: []string{"10 09:00, after 10m0s, product_viewed"},
		},
		{
			name: "nothing from before they came",
			did: []testutil.Event{
				acts("ada", at(10, 8, 59), "account_imported"), sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "search"), acts("ada", at(10, 9, 10), "signup"),
			},
			want: []string{"10 09:00, after 10m0s, search"},
		},
		{
			name: "on a later visit that day",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), sees("ada", at(10, 13, 0), "/"),
				acts("ada", at(10, 13, 5), "search"), acts("ada", at(10, 13, 10), "signup"),
			},
			want: []string{"10 13:00, after 10m0s, search"},
		},
		{
			name: "on a visit from before midnight, from its first page on",
			did: []testutil.Event{
				late(acts("ada", at(9, 23, 45), "account_imported")), late(sees("ada", at(9, 23, 50), "/")), late(acts("ada", at(9, 23, 55), "product_viewed")),
				late(sees("ada", at(10, 0, 1), "/")), late(acts("ada", at(10, 0, 5), "search")), late(acts("ada", at(10, 0, 10), "signup")),
			},
			want: []string{"9 23:50, after 20m0s, product_viewed, search"},
		},
		{
			name: "on that day, where only the visit of the day before is known",
			did: []testutil.Event{
				sees("ada", at(9, 23, 0), "/"), acts("ada", at(9, 23, 5), "product_viewed"),
				unseen(sees("ada", at(10, 9, 0), "/")), unseen(acts("ada", at(10, 9, 5), "search")), unseen(acts("ada", at(10, 9, 10), "signup")),
			},
			want: []string{"10 09:00, on no visit, after 10m0s, search"},
		},
		{
			name: "while they were away, on the visit of the day before",
			did: []testutil.Event{
				sees("ada", at(9, 23, 0), "/"), acts("ada", at(9, 23, 5), "product_viewed"),
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "search"), late(with(acts("ada", at(10, 9, 10), "signup"), autoprop.PropPassive, "true")),
			},
			want: []string{"10 09:00, after 10m0s, search"},
		},
		{
			name: "while they were on another visit too, as with two devices",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), elsewhere(sees("ada", at(10, 9, 1), "/")), acts("ada", at(10, 9, 5), "product_viewed"),
				elsewhere(acts("ada", at(10, 9, 6), "search")), elsewhere(acts("ada", at(10, 9, 10), "signup")), acts("ada", at(10, 9, 11), "add_to_cart"),
			},
			want: []string{"10 09:01, after 9m0s, search"},
		},
		{
			name: "in the millisecond in which they did something on the visit before",
			did: slices.Concat(
				[]testutil.Event{sees("ada", at(10, 9, 0), "/"), elsewhere(sees("ada", at(10, 9, 1), "/")), elsewhere(acts("ada", at(10, 9, 10), "signup"))},
				slices.Repeat([]testutil.Event{acts("ada", at(10, 9, 10), "search")}, 12),
			),
			want: []string{"10 09:01, after 9m0s"},
		},
		{
			name: "in the millisecond in which they did something on the visit after",
			did: slices.Concat(
				[]testutil.Event{sees("ada", at(10, 9, 0), "/"), elsewhere(sees("ada", at(10, 9, 1), "/")), acts("ada", at(10, 9, 10), "signup")},
				slices.Repeat([]testutil.Event{elsewhere(acts("ada", at(10, 9, 10), "search"))}, 12),
			),
			want: []string{"10 09:00, after 10m0s"},
		},
		{
			name: "while they were away, on a visit before their last",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), elsewhere(sees("ada", at(10, 9, 6), "/")),
				unseen(acts("ada", at(10, 9, 7), "coupon_applied")), with(acts("ada", at(10, 9, 10), "signup"), autoprop.PropPassive, "true"),
			},
			want: []string{"10 09:00, after 10m0s, product_viewed"},
		},
		{
			name: "while they were away, on no visit of theirs",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"),
				with(acts("ada", at(10, 13, 0), "signup"), autoprop.PropPassive, "true"),
			},
			want: []string{"10 09:00, after 4h0m0s, product_viewed"},
		},
		{
			name: "as a server said during a visit",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), sees("ada", at(10, 13, 0), "/"),
				unseen(acts("ada", at(10, 13, 5), "coupon_applied")), acts("ada", at(10, 13, 6), "search"), unseen(acts("ada", at(10, 13, 10), "signup")),
			},
			want: []string{"10 13:00, after 10m0s, coupon_applied, search"},
		},
		{
			name: "as a server said after their last page",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), sees("ada", at(10, 9, 5), "/pricing"), unseen(acts("ada", at(10, 9, 6), "coupon_applied")),
				unseen(acts("ada", at(10, 9, 10), "signup")),
			},
			want: []string{"10 09:00, after 10m0s, page_view /pricing /pricing/, coupon_applied"},
		},
		{
			name: "after more on that visit than is read",
			did: slices.Concat(
				[]testutil.Event{sees("ada", at(10, 9, 0), "/")},
				slices.Repeat([]testutil.Event{acts("ada", at(10, 9, 5), "product_viewed")}, mostOfAVisit),
				[]testutil.Event{acts("ada", at(10, 9, 10), "signup")},
			),
			want: []string{fmt.Sprint("10 09:00, after 10m0s, product_viewed x", mostOfAVisit-1)},
		},
		{
			name: "after more that day than is read",
			did: slices.Concat(
				[]testutil.Event{sees("ada", at(10, 9, 0), "/")},
				slices.Repeat([]testutil.Event{acts("ada", at(10, 9, 5), "product_viewed")}, mostOfAVisit),
				[]testutil.Event{sees("ada", at(10, 13, 0), "/"), acts("ada", at(10, 13, 5), "search"), acts("ada", at(10, 13, 10), "signup")},
			),
			want: []string{"10 13:00, after 10m0s, search"},
		},
		{
			name: "on the only visit that is known",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), sees("ada", at(10, 9, 5), "/docs"), acts("ada", at(10, 9, 6), "search"), acts("ada", at(10, 9, 10), "signup"),
			},
			want: []string{"10 09:05, after 5m0s, search"},
		},
		{
			name: "where a server sends the pages",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), unseen(acts("ada", at(10, 12, 0), "product_viewed")), unseen(acts("ada", at(10, 13, 0), "signup")),
			},
			want: []string{"10 09:00, on no visit, after 4h0m0s, product_viewed"},
		},
		{
			name: "where a server sends the pages and the event, and a browser the rest",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 12, 0), "product_viewed"), acts("ada", at(10, 15, 0), "add_to_cart"),
				unseen(acts("ada", at(10, 15, 10), "signup")),
			},
			want: []string{"10 09:00, on no visit, after 6h10m0s, product_viewed, add_to_cart"},
		},
		{
			name: "where a server sends the pages, and a browser the event",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), acts("ada", at(10, 12, 0), "product_viewed"), acts("ada", at(10, 15, 0), "add_to_cart"),
				acts("ada", at(10, 15, 10), "signup"),
			},
			want: []string{"10 15:00, after 10m0s, add_to_cart"},
		},
		{
			name: "where a server sends the event and some of the pages",
			did: []testutil.Event{
				unseen(sees("ada", at(10, 9, 0), "/")), sees("ada", at(10, 12, 0), "/docs"), acts("ada", at(10, 12, 5), "search"),
				unseen(acts("ada", at(10, 12, 10), "signup")),
			},
			want: []string{"10 12:00, after 10m0s, search"},
		},
		{
			name: "only the first time",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 10), "signup"), sees("ada", at(12, 9, 0), "/"), acts("ada", at(12, 9, 20), "signup"),
			},
			want: []string{"10 09:00, after 10m0s"},
		},
		{
			name: "for the first time before the 90 days",
			did: []testutil.Event{
				sees("ada", at(-300, 9, 0), "/"), acts("ada", at(-300, 9, 10), "signup"), sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 10), "signup"),
			},
		},
		{
			name: "today",
			did:  []testutil.Event{sees("ada", at(30, 9, 0), "/"), acts("ada", at(30, 9, 10), "signup")},
			want: []string{"30 09:00, after 10m0s"},
		},
		{
			name: "as they came",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 0), "signup")},
			want: []string{"10 09:00, after 0s"},
		},
		{
			name: "before they came",
			did:  []testutil.Event{acts("ada", at(10, 8, 58), "signup"), sees("ada", at(10, 9, 0), "/")},
		},
		{
			name: "on another day than they came",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(11, 9, 0), "signup")},
		},
		{
			name: "past midnight",
			did:  []testutil.Event{sees("ada", at(10, 23, 57), "/"), sees("ada", at(11, 0, 1), "/pricing"), acts("ada", at(11, 0, 2), "signup")},
			want: []string{"11 00:01, after 1m0s"},
		},
		{
			name:     "under another id",
			did:      []testutil.Event{sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "search"), acts("ada@example.com", at(10, 9, 10), "signup")},
			signedIn: "ada@example.com",
			want:     []string{"10 09:00, after 10m0s, search"},
		},
		{
			name: "a bot",
			did:  []testutil.Event{with(sees("ada", at(10, 9, 0), "/"), autoprop.PropBot, "true"), acts("ada", at(10, 9, 10), "signup")},
		},
	})
}

// Landing on a page isn't opening it, here as in a test.
func TestWhoOpenedAPage(t *testing.T) {
	showScenes(t, reaches(does("page_view", is("$pathname", "/pricing"))), at(30, 12, 0), []scene{
		{
			name: "from another page",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/"), sees("ada", at(10, 9, 5), "/docs"), sees("ada", at(10, 9, 10), "/pricing")},
			want: []string{"10 09:00, after 10m0s, page_view /docs /docs/"},
		},
		{
			name: "only by landing on it",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(10, 9, 5), "/docs")},
		},
		{
			name: "on a later day than they landed on it",
			did:  []testutil.Event{sees("ada", at(10, 9, 0), "/pricing"), sees("ada", at(12, 9, 0), "/"), sees("ada", at(12, 9, 10), "/pricing")},
			want: []string{"12 09:00, after 10m0s"},
		},
		{
			name: "only by landing on it, after another page had opened by itself",
			did:  []testutil.Event{with(sees("ada", at(10, 8, 0), "/docs"), autoprop.PropPassive, "true"), sees("ada", at(10, 9, 0), "/pricing")},
		},
		{
			name: "only by landing on it, after it had opened by itself",
			did:  []testutil.Event{with(sees("ada", at(10, 8, 0), "/pricing"), autoprop.PropPassive, "true"), sees("ada", at(10, 9, 0), "/pricing")},
		},
		{
			name: "after it had opened by itself",
			did: []testutil.Event{
				sees("ada", at(10, 9, 0), "/"), with(sees("ada", at(10, 9, 5), "/pricing"), autoprop.PropPassive, "true"), sees("ada", at(10, 9, 10), "/pricing"),
			},
			want: []string{"10 09:00, after 10m0s"},
		},
	})
}

// A payment comes by itself. As an outcome it counts all the same.
func TestWhoPaid(t *testing.T) {
	showScenes(t, reaches(does("payment_succeeded")), at(30, 12, 0), []scene{{
		name: "on the day they came",
		did: []testutil.Event{
			sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 9, 10), "payment_succeeded"),
		},
		want: []string{"10 09:00, after 10m0s, product_viewed"},
	}})
}

// Playing a video is never told of anybody, but it still says which visit that was.
func TestWhoPlayedAVideo(t *testing.T) {
	showScenes(t, reaches(does("video_play")), at(30, 12, 0), []scene{{
		name: "as the first thing on a later visit",
		did: []testutil.Event{
			sees("ada", at(10, 9, 0), "/"), acts("ada", at(10, 9, 5), "product_viewed"), acts("ada", at(10, 13, 0), "video_play"),
		},
		want: []string{"10 13:00, after 0s"},
	}})
}

// Days are the project's: in India one begins at 18:30 UTC.
func TestJourneysByTheProjectsClock(t *testing.T) {
	t.Run("coming back", func(t *testing.T) {
		showScenes(t, comesBack(), inIndia(30, 12, 0), []scene{{
			name: "before and after midnight",
			did:  []testutil.Event{sees("ada", inIndia(10, 9, 0), "/"), sees("ada", inIndia(18, 23, 30), "/"), sees("ada", inIndia(19, 0, 30), "/")},
			want: []string{"10 03:30, back on 2"},
		}})
	})
	t.Run("an event", func(t *testing.T) {
		showScenes(t, reaches(does("signup")), inIndia(30, 12, 0), []scene{
			{
				name: "before and after midnight",
				did:  []testutil.Event{sees("ada", inIndia(10, 23, 58), "/"), acts("ada", inIndia(11, 0, 5), "signup")},
			},
			{
				name: "on one day in India, and on two in UTC",
				did:  []testutil.Event{sees("ada", inIndia(10, 5, 0), "/"), acts("ada", inIndia(10, 5, 50), "signup")},
				want: []string{"9 23:30, after 50m0s"},
			},
		})
	})
}

func TestHowTheyCame(t *testing.T) {
	ch := newClickHouse(t)
	from := func(e testutil.Event, channel, referrer, source, campaign string) testutil.Event {
		return with(with(with(with(e, "$channel", channel), "$referrerDomain", referrer), "$utmSource", source), "$utmCampaign", campaign)
	}
	screen := func(who, name string) testutil.Event {
		return says(acts(who, at(10, 9, 1), "screen_view"), "screenName", name)
	}
	page := from(sees("page", at(10, 9, 0), "/pricing/"), "Email", "mail.example.com", "newsletter", "spring")
	again := from(sees("again", at(10, 15, 0), "/docs"), "Organic Search", "search.example.com", "", "")
	video := from(acts("only a video", at(10, 15, 0), "video_play"), "Organic Search", "search.example.com", "", "")
	id := project(t, ch, []testutil.Event{
		page, from(sees("page", at(10, 9, 5), "/docs"), "Direct", "", "", ""),
		acts("screen", at(10, 9, 0), "app_open"), screen("screen", "Home"),
		acts("nothing", at(10, 9, 0), "app_open"),
		acts("first the app", at(10, 9, 0), "app_open"), screen("first the app", "Home"), from(sees("first the app", at(10, 9, 5), "/docs"), "Email", "", "newsletter", "spring"),
		from(acts("a link to the app", at(10, 9, 0), "app_open"), "", "", "newsletter", "spring"), screen("a link to the app", "Home"),
		acts("nameless", at(10, 9, 0), "app_open"), screen("nameless", " "),
		sees("address", at(10, 9, 0), "/u/ada@example.com"),
		from(sees("garbled", at(10, 9, 0), "/"), "Paid Search", "", "caf\xe9", "caf\xe9"),
		acts("page", at(10, 9, 10), "signup"), acts("screen", at(10, 9, 10), "signup"), acts("nothing", at(10, 9, 10), "signup"),
		acts("first the app", at(10, 9, 10), "signup"), acts("a link to the app", at(10, 9, 10), "signup"),
		acts("nameless", at(10, 9, 10), "signup"), acts("address", at(10, 9, 10), "signup"), acts("garbled", at(10, 9, 10), "signup"),
		from(sees("again", at(10, 9, 0), "/pricing"), "Email", "", "newsletter", "spring"), again, acts("again", at(10, 15, 10), "signup"),
		from(sees("only a video", at(10, 9, 0), "/pricing"), "Email", "", "newsletter", "spring"), video, unseen(acts("only a video", at(10, 15, 10), "signup")),
		late(from(sees("past midnight", at(9, 23, 50), "/pricing"), "Email", "", "newsletter", "spring")),
		late(from(sees("past midnight", at(10, 0, 1), "/docs"), "Direct", "", "", "")), late(acts("past midnight", at(10, 0, 10), "signup")),
		unseen(from(sees("sent by a server", at(9, 12, 0), "/docs"), "Direct", "", "", "")),
		unseen(from(sees("sent by a server", at(10, 9, 0), "/pricing"), "Email", "", "newsletter", "spring")), unseen(acts("sent by a server", at(10, 9, 10), "signup")),
		unseen(from(sees("pages by a server", at(10, 9, 0), "/pricing"), "Email", "", "newsletter", "spring")),
		from(acts("pages by a server", at(10, 9, 5), "product_viewed"), "Direct", "", "", ""), unseen(acts("pages by a server", at(10, 9, 10), "signup")),
	})
	// A server's events of the very moment they came.
	var more []testutil.Event
	for range 12 {
		more = append(more, unseen(acts("page", at(10, 9, 0), "greeted")), unseen(acts("sent by a server", at(10, 9, 0), "greeted")))
	}
	more = append(more, from(sees("a long visit", at(10, 9, 0), "/pricing"), "Email", "", "newsletter", "spring"), acts("a long visit", at(10, 9, 10), "signup"))
	for range mostOfAVisit {
		more = append(more, acts("a long visit", at(10, 9, 5), "product_viewed"))
	}
	insert(t, ch, id, more)
	got := map[string]*ideasv1.Journey{}
	for _, j := range shows(ch).everybody(t, id, reaches(does("signup")), at(30, 12, 0)) {
		got[who(j)] = j
	}
	arrival := func(channel, referrer, source, campaign string, landing *commonv1.EventFilter) *ideasv1.Arrival {
		return ideasv1.Arrival_builder{
			Channel: &channel, ReferrerDomain: &referrer, UtmSource: &source, UtmCampaign: &campaign, Landing: landing,
		}.Build()
	}
	pages := func(paths ...string) *commonv1.EventFilter {
		f := in("$pathname", paths...)
		f.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
		return does("page_view", f)
	}
	home := is("screenName", "Home")
	home.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)
	for name, want := range map[string]*ideasv1.Arrival{
		"page":              arrival("Email", "mail.example.com", "newsletter", "spring", pages("/pricing", "/pricing/")),
		"screen":            arrival("", "", "", "", does("screen_view", home)),
		"nothing":           arrival("", "", "", "", nil),
		"first the app":     arrival("", "", "", "", does("screen_view", home)),
		"a link to the app": arrival("", "", "newsletter", "spring", does("screen_view", home)),
		"nameless":          arrival("", "", "", "", nil),
		"address":           arrival("", "", "", "", nil),
		"garbled":           arrival("Paid Search", "", "caf\ufffd", "caf\ufffd", pages("/")),
		"again":             arrival("Organic Search", "search.example.com", "", "", pages("/docs", "/docs/")),
		"only a video":      arrival("Organic Search", "search.example.com", "", "", nil),
		"past midnight":     arrival("Email", "", "newsletter", "spring", pages("/pricing", "/pricing/")),
		"sent by a server":  arrival("Email", "", "newsletter", "spring", pages("/pricing", "/pricing/")),
		"pages by a server": arrival("Email", "", "newsletter", "spring", pages("/pricing", "/pricing/")),
		"a long visit":      arrival("Email", "", "newsletter", "spring", pages("/pricing", "/pricing/")),
	} {
		if !proto.Equal(got[name].GetArrival(), want) {
			t.Errorf("%s came by %v, want %v", name, got[name].GetArrival(), want)
		}
		if err := protovalidate.Validate(got[name]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, want := range map[string]string{"page": page.SessionID, "again": again.SessionID, "only a video": video.SessionID, "sent by a server": ""} {
		if s := got[name].GetSessionId(); s != want {
			t.Errorf("%s: the session is %q, want that of the visit on which they signed up, %q", name, s, want)
		}
	}
	if got["page"].GetProfile().GetActivity() == nil {
		t.Errorf("a visitor is %v, want who they are with what Profiles sums up", got["page"])
	}
}

// The team of a young project came first and comes back most often, so nobody is to see it at the top.
func TestWhoComesFirst(t *testing.T) {
	ch := newClickHouse(t)
	came := func(who string, days ...int) []testutil.Event {
		events := []testutil.Event{acts(who, at(days[0], 9, 30), "product_viewed")}
		for _, d := range days {
			events = append(events, sees(who, at(d, 9, 0), "/"))
		}
		return events
	}
	id := project(t, ch, slices.Concat(
		came("team", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12),
		came("second week's first day", 5, 12), came("second week's last", 6, 19), came("the day before it", 7, 13), came("the day after it", 8, 22),
		came("next day", 20, 21), came("second week and the fourth", 4, 13, 27), came("second week's first hour", 3),
		[]testutil.Event{
			sees("second week's first hour", at(10, 8, 0), "/"), sees("second week's first hour", at(10, 9, 59), "/"),
			sees("only landed", at(10, 9, 0), "/"), sees("only landed", at(17, 9, 0), "/"),
		},
	))
	s := shows(ch)
	var got []string
	for _, j := range s.everybody(t, id, comesBack(), at(30, 12, 0)) {
		got = append(got, who(j))
	}
	want := []string{
		"second week's last", "second week's first day", "second week and the fourth", "second week's first hour", "team",
		"next day", "the day after it", "the day before it", "only landed",
	}
	if !slices.Equal(got, want) {
		t.Errorf("they come as %q, want %q", got, want)
	}

	got = nil
	for _, j := range s.everybody(t, id, reaches(does("product_viewed")), at(30, 12, 0)) {
		got = append(got, who(j))
	}
	want = []string{
		"next day", "the day after it", "the day before it", "second week's last", "second week's first day", "second week and the fourth",
		"second week's first hour", "team",
	}
	if !slices.Equal(got, want) {
		t.Errorf("those who did an event come as %q, want the newest first, %q", got, want)
	}
}

// The others say what is worth telling: what nearly everybody does isn't.
func TestJourneysBesideOthers(t *testing.T) {
	ch := newClickHouse(t)
	visit := func(who string, t time.Time, did ...string) []testutil.Event {
		events := []testutil.Event{sees(who, t, "/")}
		for i, kind := range did {
			events = append(events, acts(who, t.Add(time.Duration(i+1)*time.Minute), kind))
		}
		return events
	}
	var events []testutil.Event
	for i := range 30 {
		other := fmt.Sprint("other", i)
		events = append(events, visit(other, at(20+i%4, 9, i), "tour_seen")...)
		// Neither counts as what they did on the day one looks at.
		events = append(events, acts(other, at(20+i%4, 8, 0), "greeted"), acts(other, at(26, 9, 0), "greeted"))
	}
	// None of these saw the tour, and there are enough of each to make it something that not everybody sees.
	for i := range 12 {
		bot, away, today, longAgo := fmt.Sprint("bot", i), fmt.Sprint("away", i), fmt.Sprint("today", i), fmt.Sprint("long ago", i)
		events = append(events,
			with(sees(bot, at(24, 9, i), "/"), autoprop.PropBot, "true"),
			with(sees(away, at(24, 9, i), "/"), autoprop.PropPassive, "true"),
			acts(today, at(25, 9, 0), "account_imported"), sees(today, at(30, 9, i), "/"), // and may still see it
			sees(longAgo, at(-100, 9, 0), "/"), sees(longAgo, at(1, 9, i), "/"),
			sees("a regular", at(-100, 9, 0), "/"), sees("a regular", at(5+i, 9, 0), "/"), // who is one visitor
		)
	}
	events = append(events, visit("ada", at(21, 10, 0), "tour_seen", "greeted", "invite_sent")...)
	events = append(events, sees("ada", at(28, 10, 0), "/"))
	id := project(t, ch, events)
	for name, outcome := range map[string]*ideasv1.Outcome{"coming back": comesBack(), "an event": reaches(does("invite_sent"))} {
		got := shows(ch).everybody(t, id, outcome, at(30, 12, 0))
		if len(got) != 1 || !slices.Equal(told(got[0].GetSteps()), map[string][]string{
			"coming back": {"greeted", "invite_sent"}, "an event": {"greeted"},
		}[name]) {
			t.Errorf("%s: the journeys are %v, want ada's without the tour that everybody sees", name, got)
		}
	}
}

// However many bots there are, people who came back in another week, or people who came on one day alone and got a push since
// or a bill long before, they don't take everybody else's place.
func TestJourneysInACrowd(t *testing.T) {
	ch := newClickHouse(t)
	events := []testutil.Event{
		sees("ada", at(20, 9, 0), "/"), sees("ada", at(22, 9, 0), "/"), sees("bo", at(10, 9, 0), "/"), sees("bo", at(18, 9, 0), "/"),
	}
	for i := range mostLookedAt {
		regular, pushed, billed, bot := fmt.Sprint("regular", i), fmt.Sprint("pushed", i), fmt.Sprint("billed", i), fmt.Sprint("bot", i)
		events = append(events,
			sees(regular, at(1, 9, 0), "/"), sees(regular, at(29, 9, 0), "/"),
			sees(pushed, at(21, 9, 0), "/"), sees(pushed, at(21, 15, 0), "/"), acts(pushed, at(23, 9, 0), "notification_received"),
			acts(billed, at(11, 9, 0), "invoice_paid"), sees(billed, at(29, 9, 0), "/"),
			with(sees(bot, at(2, 9, 0), "/"), autoprop.PropBot, "true"), with(sees(bot, at(29, 9, 0), "/"), autoprop.PropBot, "true"))
	}
	got := shows(ch).everybody(t, project(t, ch, events), comesBack(), at(30, 12, 0))
	if len(got) != mostShown || who(got[0]) != "bo" || who(got[1]) != "ada" {
		t.Errorf("there are %d people, want %d with bo and ada first: %v", len(got), mostShown, got)
	}
}

// Without cookies nobody is singled out, so these visitors only count among the others.
func TestVisitorsWithoutCookiesAreNeverShown(t *testing.T) {
	ch := newClickHouse(t)
	visit := func(who string, day int, did ...string) []testutil.Event {
		events := []testutil.Event{sees(who, at(day, 9, 0), "/")}
		for i, kind := range did {
			events = append(events, acts(who, at(day, 9, i+1), kind))
		}
		return events
	}
	events := visit("ada", 20, "tour_seen", "greeted", "signup")
	for i := range mostLookedAt {
		events = append(events, visit(fmt.Sprint("cookieless-", i), 21, "tour_seen", "signup")...)
	}
	got := shows(ch).everybody(t, project(t, ch, events), reaches(does("signup")), at(30, 12, 0))
	if len(got) != 1 || story(got[0]) != "20 09:00, after 3m0s, greeted" {
		t.Errorf("there are %d people, want ada alone, without the tour that everybody sees: %v", len(got), got)
	}
}

// Where hardly anybody accepts cookies, too few first days are left to say what nearly everybody does. Visits say it then, if
// there are enough of them.
func TestComingBackBesideVisits(t *testing.T) {
	ch := newClickHouse(t)
	for _, c := range []struct {
		firstDays, visits int
		want              string
	}{
		{10, 30, "tour_seen, quiz_taken, note_saved, link_shared"}, // all ten greeted
		{9, 10, "greeted, quiz_taken, note_saved, link_shared"},    // everybody saw the tour on their visit
		{9, 9, "tour_seen, greeted, quiz_taken, link_shared"},      // half of the nine shared a link
	} {
		events := []testutil.Event{sees("ada", at(20, 9, 0), "/"), sees("ada", at(28, 9, 0), "/"), acts("ada", at(28, 9, 1), "tour_seen")}
		for i, kind := range []string{"tour_seen", "greeted", "quiz_taken", "note_saved", "link_shared"} {
			events = append(events, acts("ada", at(20, 9, i+1), kind))
		}
		for i := range c.firstDays - 1 {
			other := fmt.Sprint("other", i)
			events = append(events, sees(other, at(-20, 9, i), "/"), acts(other, at(-20, 10, i), "greeted"))
			if i%2 == 0 {
				events = append(events, acts(other, at(-20, 11, i), "link_shared"))
			}
		}
		for i := range c.visits - 1 {
			visitor := fmt.Sprint("cookieless-", i)
			events = append(events, sees(visitor, at(21, 9, i), "/"), acts(visitor, at(21, 10, i), "tour_seen"))
		}
		got := shows(ch).everybody(t, project(t, ch, events), comesBack(), at(30, 12, 0))
		if len(got) != 1 || story(got[0]) != "20 09:00, back on 1, "+c.want {
			t.Errorf("beside %d first days and %d visits the journeys are %v, want %q alone", c.firstDays, c.visits, got, c.want)
		}
	}
}

// An event can come in late, as from a phone that was offline. All pages show the list as it was before.
func TestLateEventsMoveNobody(t *testing.T) {
	ch := newClickHouse(t)
	now := at(30, 12, 0)
	cameBack := []testutil.Event{
		sees("ada", at(20, 9, 0), "/"), sees("ada", at(28, 9, 0), "/"), sees("bo", at(19, 9, 0), "/"), sees("bo", at(27, 9, 0), "/"),
	}
	var greeted, came []testutil.Event
	for i := range 18 {
		other := fmt.Sprint("other", i)
		greeted, came = append(greeted, acts(other, at(21, 9, 5), "greeted")), append(came, sees(other, at(21, 9, 0), "/"))
	}
	for name, c := range map[string]struct {
		outcome      *ideasv1.Outcome
		before, late []testutil.Event
	}{
		"what one of them did":    {comesBack(), cameBack, []testutil.Event{acts("bo", at(19, 9, 5), "greeted")}},
		"somebody else came back": {comesBack(), cameBack, []testutil.Event{sees("cy", at(21, 9, 0), "/"), sees("cy", at(29, 9, 0), "/")}},
		"somebody else signed up": {
			reaches(does("signup")),
			[]testutil.Event{
				sees("ada", at(20, 9, 0), "/"), acts("ada", at(20, 9, 10), "signup"), sees("bo", at(19, 9, 0), "/"), acts("bo", at(19, 9, 10), "signup"),
				sees("cy", at(21, 9, 0), "/"),
			},
			[]testutil.Event{acts("cy", at(21, 9, 10), "signup")},
		},
		"others came, who all did what one of them did": {
			reaches(does("signup")),
			append(greeted,
				sees("ada", at(19, 9, 0), "/"), acts("ada", at(19, 9, 5), "greeted"), acts("ada", at(19, 9, 10), "signup"),
				sees("bo", at(20, 9, 0), "/"), acts("bo", at(20, 9, 10), "signup"),
			),
			came,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, id := shows(ch), project(t, ch, c.before)
			page := func(token string, asked time.Time) (string, string) {
				t.Helper()
				page, next, err := s.List(t.Context(), id, "UTC", c.outcome, 1, token, asked)
				if err != nil || len(page) != 1 {
					t.Fatalf("a page of one has %v and the error %v", page, err)
				}
				return who(page[0]), next
			}
			first, token := page("", now)
			for i := range c.late {
				c.late[i].InsertTime = now
			}
			insert(t, ch, id, c.late)
			if second, _ := page(token, now.Add(time.Hour)); first != "ada" || second != "bo" {
				t.Errorf("the pages have %s and then %s, want ada and bo", first, second)
			}
		})
	}
}

func TestPagesOfJourneys(t *testing.T) {
	ch := newClickHouse(t)
	now := at(30, 12, 0)
	var events []testutil.Event
	for i := range 45 {
		who, came := fmt.Sprint("visitor ", i), at(15, 9, 59-i)
		events = append(events, sees(who, came, "/"), acts(who, came.Add(10*time.Second), "product_viewed"), sees(who, came.Add(8*day), "/"))
	}
	// Their second week begins after the first page was asked for, though within its second.
	events = append(events, sees("visitor late", now.Add(-7*day), "/"), sees("visitor late", now.Add(100*time.Millisecond), "/"))
	id := project(t, ch, events)
	// A deleted person, whose events are still there.
	if err := ch.Exec(t.Context(), "insert into profiles (project_id, id, external_id, properties, is_deleted) values (?, 'gone', 'visitor 2', '{}', 1)", id); err != nil {
		t.Fatal(err)
	}
	s := shows(ch)
	page := func(size int, token string, now time.Time) ([]string, string) {
		t.Helper()
		got, next, err := s.List(t.Context(), id, "UTC", comesBack(), size, token, now)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, j := range got {
			names = append(names, strings.TrimPrefix(who(j), "visitor "))
		}
		return names, next
	}
	first, token := page(0, "", now.Add(300*time.Millisecond))
	if want := []string{"0", "1", "3", "4"}; !slices.Equal(first, want) || token != fmt.Sprintf("%d_5", now.Unix()) {
		t.Errorf("the first page has %q and the token %q, want %q without the deleted 2", first, token, want)
	}
	// Somebody new, who would be first by now.
	insert(t, ch, id, []testutil.Event{sees("visitor new", now.Add(-30*time.Hour), "/"), sees("visitor new", now.Add(time.Hour), "/")})
	insert(t, ch, id, []testutil.Event{sees("visitor newer", at(22, 13, 0), "/"), sees("visitor newer", now.Add(time.Hour), "/")})
	if second, _ := page(3, token, now.Add(2*time.Hour)); !slices.Equal(second, []string{"5", "6", "7"}) {
		t.Errorf("the second page has %q two hours later, want 5 to 7, as the list was", second)
	}
	if late, _ := page(3, token, now.Add(25*time.Hour)); !slices.Equal(late, []string{"3", "4", "5"}) {
		t.Errorf("the second page has %q a day later, want 3 to 5, as the list is by then", late)
	}
	if got, next := page(1, fmt.Sprintf("%d_3", now.Add(time.Hour).Unix()), now); !slices.Equal(got, []string{"3"}) || next != fmt.Sprintf("%d_4", now.Unix()) {
		t.Errorf("a token from the future leads to %q and %q, want 3 and the list as it is now", got, next)
	}
	if all, end := page(40, "", now); len(all) != 39 || end != "" {
		t.Errorf("there are %d people and the token %q, want 39 of the first 40, and no more", len(all), end)
	}
	if none, end := page(4, fmt.Sprintf("%d_99", now.Unix()), now); len(none) != 0 || end != "" {
		t.Errorf("past the end there are %q and the token %q, want nothing", none, end)
	}
}

// The people are those a test counts as having got there, when they came then.
func TestJourneysAgreeWithATest(t *testing.T) {
	ch := newClickHouse(t)
	source := rand.NewChaCha8([32]byte{1})
	r := rand.New(source)
	var events []testutil.Event
	for i := range 60 {
		who := fmt.Sprintf("visitor-%d", i)
		for range 1 + r.IntN(8) {
			when := at([]int{10, 11, 18}[r.IntN(3)], 9, 0).Add(time.Duration(r.IntN(20)) * time.Millisecond)
			e := acts(who, when, "signup")
			switch r.IntN(4) {
			case 0:
				e = sees(who, when, []string{"/", "/pricing"}[r.IntN(2)])
			case 1:
				e = acts(who, when, "app_open")
			case 2:
				e = acts(who, when, "search")
			}
			e.EventID = uuid.Must(uuid.NewRandomFromReader(source)).String()
			events = append(events, e)
		}
	}
	random := project(t, ch, events)
	for name, c := range map[string]struct {
		project string
		outcome *commonv1.EventFilter
	}{
		"coming back": {project(t, ch, visitors("visitor", 45, at(1, 9, 0))), nil}, // none of them on any day but one of the second week
		"signing up":  {random, does("signup")}, "opening the app": {random, does("app_open")}, "a page": {random, does("page_view", is("$pathname", "/pricing"))},
	} {
		t.Run(name, func(t *testing.T) {
			ideas := about(c.outcome, does("search"))
			tested, _ := reads(insights.NewExecutor(ch)).see(t, c.project, ideas, window{at(1, 0, 0), at(30, 0, 0)})
			var want, got []time.Time
			for _, a := range tested.arrivals {
				if a.reached {
					want = append(want, a.at)
				}
			}
			for _, j := range shows(ch).everybody(t, c.project, ideas[0].GetOutcome(), at(30, 12, 0)) {
				got = append(got, j.GetStartTime().AsTime())
			}
			slices.SortFunc(got, time.Time.Compare)
			if len(want) < 5 || len(want) >= mostShown {
				t.Fatalf("a test counts %d people, too few or too many to compare", len(want))
			}
			if !slices.EqualFunc(got, want, time.Time.Equal) {
				t.Errorf("they came at %v, a test says %v", got, want)
			}
		})
	}
}

// Somebody with a great many ids is an account that everybody uses, and a query can't hold them all.
func TestPeopleOfManyIDs(t *testing.T) {
	ids := func(n int, id string) stay {
		var s stay
		for range n {
			s.ids = append(s.ids, id)
		}
		return s
	}
	long := strings.Repeat("a", 250)
	for name, c := range map[string]struct {
		stays []stay
		want  int
	}{
		"nobody":            {nil, 0},
		"all":               {[]stay{ids(100, long), ids(100, long)}, 2},
		"as many as fit":    {[]stay{ids(100, long), ids(100, long), ids(100, long), ids(1, "a")}, 2},
		"quoted characters": {[]stay{ids(100, strings.Repeat(`\`, 250)), ids(100, strings.Repeat("'", 250)), ids(1, "a")}, 1},
	} {
		if got := fitting(c.stays); got != c.want {
			t.Errorf("%s: room for the first %d, want %d", name, got, c.want)
		}
	}
}

func TestAccountsOfManyPeople(t *testing.T) {
	ch := newClickHouse(t)
	id := uuid.NewString()
	var events []testutil.Event
	for account, ids := range map[string]int{"family": mostIDs - 2, "the whole office": mostIDs + 1} {
		for i := range ids {
			events = append(events, sees(fmt.Sprint(account, i), at(10, 9, 0), "/"))
		}
		events = append(events, acts(account+"0", at(10, 9, 5), "signup"), sees(account+"0", at(18, 9, 0), "/"))
		profile := uuid.NewString()
		for _, insert := range []string{
			"insert into profiles (project_id, id, external_id, properties) select ?, ?, ?, '{}' from numbers(1 + 0 * ?)",
			"insert into profile_aliases (project_id, profile_id, alias_id) select ?, ?, concat(?, toString(number)) from numbers(?)",
		} {
			if err := ch.Exec(t.Context(), insert, id, profile, account, ids); err != nil {
				t.Fatal(err)
			}
		}
	}
	insert(t, ch, id, events)
	for name, outcome := range map[string]*ideasv1.Outcome{"coming back": comesBack(), "an event": reaches(does("signup"))} {
		got := shows(ch).everybody(t, id, outcome, at(30, 12, 0))
		if len(got) != 1 || who(got[0]) != "family" {
			t.Errorf("%s: %d people, %v, want only the family", name, len(got), got)
		}
	}
}

// No idea can have an outcome this long either, and nothing is read for it.
func TestJourneysOfATooLongOutcome(t *testing.T) {
	long := reaches(does("page_view", is("$pathname", strings.Repeat("a", 8<<10))))
	_, _, err := NewJourneys(reads(&failing{err: errors.New("it was read")}), nil).List(t.Context(), "", "UTC", long, 0, "", at(30, 12, 0))
	if invalid, ok := errors.AsType[*InvalidEventError](err); !ok || !strings.Contains(invalid.Message, "The outcome's filters are too long") {
		t.Errorf("%v, want an InvalidEventError about the outcome", err)
	}
}

// failing is a reader whose query fails once left is 0.
type failing struct {
	reader
	left atomic.Int32
	err  error
}

func (f *failing) EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	if f.left.Add(-1) == -1 {
		return f.err
	}
	return f.reader.EachRow(ctx, what, projectID, sql, args, scan)
}

// unfound is people whom nobody can look up.
type unfound struct{ err error }

func (u unfound) GetByID(context.Context, string, string, bool) (profiles.Profile, error) {
	return profiles.Profile{}, u.err
}

// Whoever asked must hear which limit a query hit, and the logs must not hear whom it was about.
func TestJourneysPassErrorsOn(t *testing.T) {
	ch := newClickHouse(t)
	id := project(t, ch, []testutil.Event{
		sees("ada@example.com", at(10, 9, 0), "/"), acts("ada@example.com", at(10, 9, 5), "signup"), sees("ada@example.com", at(18, 9, 0), "/"),
	})
	limit := &insights.LimitError{Message: "too slow"}
	for name, c := range map[string]struct {
		outcome *ideasv1.Outcome
		queries int
	}{"coming back": {comesBack(), 6}, "an event": {reaches(does("signup")), 6}} {
		for n := range c.queries + 1 {
			queries := &failing{reader: insights.NewExecutor(ch), err: limit}
			queries.left.Store(int32(n))
			got, _, err := NewJourneys(reads(queries), profiles.NewService(nil, ch)).List(t.Context(), id, "UTC", c.outcome, 4, "", at(30, 12, 0))
			if fails := n < c.queries; errors.Is(err, limit) != fails || (len(got) == 0) != fails {
				t.Errorf("%s, with query %d failing: %v, %v, want it to fail: %t", name, n+1, got, err, fails)
			}
		}
	}

	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(before)
	down := errors.New("no ClickHouse here")
	if _, _, err := NewJourneys(reads(insights.NewExecutor(ch)), unfound{down}).
		List(t.Context(), id, "UTC", comesBack(), 4, "", at(30, 12, 0)); !errors.Is(err, down) {
		t.Errorf("with nobody to ask who they are: %v, want %v", err, down)
	}
	if !strings.Contains(logs.String(), "no ClickHouse here") || strings.Contains(logs.String(), "ada") {
		t.Errorf("the logs say %q, want why it failed and not for whom", logs.String())
	}
}
