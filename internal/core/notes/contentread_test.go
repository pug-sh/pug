package notes

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/testutil"
)

// opens gives n visitors of project's Android app, prefix-0 to prefix-(n-1), one content_opened each with props as its own
// properties, evenly over the two hours from from. Each arrives two seconds after its date, as a phone online sends it.
func opens(project, prefix string, n int, from time.Time, props map[string]string) []testutil.Event {
	events := make([]testutil.Event, n)
	for i := range events {
		when := from.Add(2 * time.Hour * time.Duration(i) / time.Duration(n))
		events[i] = testutil.Event{
			EventID:    uuid.NewString(),
			ProjectID:  project,
			DistinctID: fmt.Sprintf("%s-%d", prefix, i),
			Kind:       "content_opened",
			SessionID:  uuid.NewString(),
			Auto:       map[string]string{autoprop.PropPlatform: "android"},
			Custom:     props,
			OccurTime:  when,
			InsertTime: when.Add(2 * time.Second),
		}
	}
	return events
}

// ofKind gives every event a kind.
func ofKind(kind string, events []testutil.Event) []testutil.Event {
	for i := range events {
		events[i].Kind = kind
	}
	return events
}

// arriving gives every event the time it arrived at.
func arriving(at time.Time, events []testutil.Event) []testutil.Event {
	for i := range events {
		events[i].InsertTime = at
	}
	return events
}

// byID is one property of an event, such as content_id.
func byID(property, id string) map[string]string { return map[string]string{property: id} }

// contentReader is a reader over an empty ClickHouse, and a function that seeds it.
func contentReader(t *testing.T) (reader, func(...[]testutil.Event)) {
	t.Helper()
	f := newFixture(t)
	return reader{ch: f.ch.Conn}, func(events ...[]testutil.Event) {
		t.Helper()
		f.insert(t, slices.Concat(events...)...)
	}
}

func TestNameProperty(t *testing.T) {
	want := []string{
		"content_name", "contentName", "product_name", "productName", "video_name", "videoName",
		"audio_name", "audioName", "item_name", "itemName",
	}
	for i, id := range contentIDs {
		if got := nameProperty(id); got != want[i] {
			t.Errorf("nameProperty(%q) = %q, want %q", id, got, want[i])
		}
	}
}

func TestContentProjects(t *testing.T) {
	r, insert := contentReader(t)
	since := at(8, 0, 0)
	insert(
		opens("own-spelling", "a", 1, at(9, 0, 0), byID("content_id", "harbour-lights")),
		opens("sdk-spelling", "a", 1, at(9, 0, 0), byID("productId", "rain-jacket")),
		opens("stopped", "a", 1, at(7, 0, 0), byID("content_id", "harbour-lights")),
		opens("no-id", "a", 1, at(9, 0, 0), byID("contentType", "film")),
		tagged(opens("not-its-own", "a", 1, at(9, 0, 0), nil), "content_id", "harbour-lights"),
		opens("not-asked", "a", 1, at(9, 0, 0), byID("content_id", "harbour-lights")),
	)

	got, err := r.contentProjects(t.Context(), []string{"own-spelling", "sdk-spelling", "stopped", "no-id", "not-its-own"}, since)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"own-spelling", "sdk-spelling"}; !slices.Equal(got, want) {
		t.Errorf("projects = %q, want %q", got, want)
	}
}

func TestAppVisitors(t *testing.T) {
	r, insert := contentReader(t)
	insert(
		opens("app", "both", 3, at(12, 0, 0), nil),
		tagged(opens("app", "both", 3, at(12, 0, 0), nil), autoprop.PropPlatform, "ios"),
		tagged(opens("app", "desk", 1, at(12, 0, 0), nil), autoprop.PropPlatform, "windows"),
		tagged(opens("app", "page", 9, at(12, 0, 0), nil), autoprop.PropPlatform, "web"),
		tagged(opens("app", "robot", 9, at(12, 0, 0), nil), autoprop.PropBot, "true"),
		opens("app", "next", 2, at(13, 0, 0), nil),
		tagged(opens("site", "page", 9, at(12, 0, 0), nil), autoprop.PropPlatform, "web"),
	)

	got, err := r.appVisitors(t.Context(), []string{"app", "site"}, []time.Time{at(12, 0, 0), at(13, 0, 0)}, at(14, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{4, 2}; !slices.Equal(got["app"].visitors, want) {
		t.Errorf("app's visitors = %v, want %v", got["app"].visitors, want)
	}
	if _, ok := got["site"]; ok {
		t.Errorf("a website has app visitors: %v", got["site"].visitors)
	}
}

// list names each of a day's content with its visitors.
func list(day []opened) []string {
	var out []string
	for _, o := range day {
		out = append(out, fmt.Sprintf("%s %s %d", o.property, o.id, o.visitors))
	}
	return out
}

// Each case is a project of its own, and the bar is 15 visitors.
func TestDayContent(t *testing.T) {
	r, insert := contentReader(t)
	lights := byID("content_id", "harbour-lights")
	for _, tc := range []struct {
		name   string
		events func(p string) []testutil.Event
		want   []string
	}{
		{"at the bar, and under it", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), lights), opens(p, "a", 14, at(14, 0, 0), byID("content_id", "salt-road")))
		}, []string{"content_id harbour-lights 15"}},
		{"the most visitors first", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 16, at(14, 0, 0), byID("content_id", "salt-road")), opens(p, "a", 17, at(14, 0, 0), lights))
		}, []string{"content_id harbour-lights 17", "content_id salt-road 16"}},
		{"as many each, by their ids", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), byID("content_id", "salt-road")), opens(p, "a", 15, at(14, 0, 0), lights))
		}, []string{"content_id harbour-lights 15", "content_id salt-road 15"}},
		{"twice each", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 14, at(14, 0, 0), lights), opens(p, "a", 14, at(14, 0, 0), lights))
		}, nil},
		{"on other days", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 14, at(14, 0, 0), lights), opens(p, "b", 14, at(13, 0, 0), lights), opens(p, "c", 14, at(15, 0, 0), lights))
		}, nil},
		{"in our SDKs' spelling", func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), byID("productId", "rain-jacket"))
		}, []string{"productId rain-jacket 15"}},
		{"on the website", func(p string) []testutil.Event {
			return tagged(opens(p, "a", 15, at(14, 0, 0), lights), autoprop.PropPlatform, "web")
		}, nil},
		{"by robots", func(p string) []testutil.Event {
			return tagged(opens(p, "a", 15, at(14, 0, 0), lights), autoprop.PropBot, "true")
		}, nil},
		{"with no id", func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), byID("content_id", ""))
		}, nil},
		{"beside more visitors who sent another property empty", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), byID("videoId", "harbour-lights")), opens(p, "b", 16, at(14, 0, 0), byID("content_id", "")))
		}, []string{"videoId harbour-lights 15"}},
		{"with an id of 400 bytes, and with one of 401", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), byID("content_id", strings.Repeat("a", 400))),
				opens(p, "a", 15, at(14, 0, 0), byID("content_id", strings.Repeat("b", 401))))
		}, []string{"content_id " + strings.Repeat("a", 400) + " 15"}},
		// The property that the most visitors sent, whatever they opened with it.
		{"with one id in two properties", func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 16, at(14, 0, 0), map[string]string{"content_id": "harbour-lights", "videoId": "harbour-lights"}),
				opens(p, "b", 1, at(14, 0, 0), byID("videoId", "salt-road")))
		}, []string{"videoId harbour-lights 16"}},
		{"with one id in both spellings", func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), map[string]string{"content_id": "harbour-lights", "contentId": "harbour-lights"})
		}, []string{"content_id harbour-lights 15"}},
		{"beside many ids in a property that fewer sent", func(p string) []testutil.Event {
			events := slices.Concat(opens(p, "a", 15, at(14, 0, 0), lights), opens(p, "b", 1, at(14, 0, 0), byID("content_id", "salt-road")))
			for i := range maxDayContent {
				events = append(events, opens(p, "a", 15, at(14, 0, 0), byID("videoId", fmt.Sprintf("clip-%d", i)))...)
			}
			return events
		}, []string{"content_id harbour-lights 15"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insert(tc.events(tc.name))

			got, err := r.dayContent(t.Context(), tc.name, at(14, 0, 0), at(15, 0, 0), 15)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(list(got), tc.want) {
				t.Errorf("content = %q, want %q", list(got), tc.want)
			}
		})
	}
}

// Anyone with an app's public key can make up ids, long ones and many. A query
// that names all of a day's still fits what ClickHouse takes.
func TestDayContentIsCapped(t *testing.T) {
	r, insert := contentReader(t)
	var events []testutil.Event
	for i := range maxDayContent + 1 {
		id := strings.Repeat("'", maxContentIDBytes-3) + fmt.Sprintf("%03d", i)
		events = append(events, opens("app", "a", 15, at(14, 0, 0), byID("content_id", id))...)
	}
	insert(events)

	day, err := r.dayContent(t.Context(), "app", at(14, 0, 0), at(15, 0, 0), 15)
	if err != nil {
		t.Fatal(err)
	}
	if len(day) != maxDayContent {
		t.Fatalf("%d pieces of content, want %d", len(day), maxDayContent)
	}
	ids := make([]string, len(day))
	for i, o := range day {
		ids[i] = o.id
	}
	known, err := r.openedBefore(t.Context(), "app", "content_id", ids, at(14, 0, 0), at(15, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != len(ids) {
		t.Errorf("found %d of %d", len(known), len(ids))
	}
}

// An event that only showed content, or told of it, opened nothing.
func TestDayContentWhatOpens(t *testing.T) {
	r, insert := contentReader(t)
	opening := []string{"content_opened", "notification_opened", "purchase", "showroom_entered", "unseen_episode_played"}
	for _, kind := range slices.Concat(opening, []string{
		"notification_received", "notification_dismissed", "product_list_viewed", "recommendation_viewed",
		"banner_impression", "bannerImpressions", "Card-Shown", "popup.displayed", "tile_seen", "rowVisible",
	}) {
		insert(ofKind(kind, opens("app", kind, 15, at(14, 0, 0), byID("item_id", kind))))
	}

	day, err := r.dayContent(t.Context(), "app", at(14, 0, 0), at(15, 0, 0), 15)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range day {
		got = append(got, o.id)
	}
	slices.Sort(got)
	if !slices.Equal(got, opening) {
		t.Errorf("kinds that open content = %q, want %q", got, opening)
	}
}

func TestDayContentTimes(t *testing.T) {
	r, insert := contentReader(t)
	insert(opens("app", "a", 16, at(14, 0, 0), byID("content_id", "harbour-lights")))

	got, err := r.dayContent(t.Context(), "app", at(14, 0, 0), at(15, 0, 0), 15)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%d pieces of content, want 1", len(got))
	}
	if first, last := at(14, 0, 0), at(14, 0, 0).Add(2*time.Hour-2*time.Hour/16); !got[0].first.Equal(first) || !got[0].last.Equal(last) {
		t.Errorf("opened from %v to %v, want %v to %v", got[0].first, got[0].last, first, last)
	}
}

func TestOpenedBefore(t *testing.T) {
	r, insert := contentReader(t)
	insert(
		opens("app", "a", 1, at(2, 0, 0), byID("content_id", "known")),
		opens("app", "b", 3, at(2, 0, 0), byID("content_id", "known")),
		arriving(at(12, 0, 0), opens("app", "slow-clock", 1, at(2, 0, 0), byID("content_id", "new"))),
		opens("app", "c", 1, at(9, 0, 0), byID("content_id", "new")),
		opens("app", "d", 1, at(0, 23, 0), byID("content_id", "older-than-we-look")),
		opens("app", "e", 1, at(2, 0, 0), byID("video_id", "other-property")),
		opens("app", "f", 1, at(2, 0, 0), byID("content_id", "not-asked")),
		opens("another", "g", 1, at(2, 0, 0), byID("content_id", "other-project")),
		tagged(opens("app", "h", 1, at(2, 0, 0), byID("content_id", "website")), autoprop.PropPlatform, "web"),
		tagged(opens("app", "i", 1, at(2, 0, 0), byID("content_id", "robot")), autoprop.PropBot, "true"),
		ofKind("banner_impression", opens("app", "j", 1, at(2, 0, 0), byID("content_id", "only-shown"))),
	)

	got, err := r.openedBefore(t.Context(), "app", "content_id",
		[]string{"known", "new", "older-than-we-look", "other-property", "other-project", "website", "robot", "only-shown"}, at(1, 0, 0), at(8, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"known": true}; !maps.Equal(got, want) {
		t.Errorf("opened before = %v, want %v", got, want)
	}
}

// The day's other content is new when openedBefore wouldn't know it, and a note needn't be able to print its id.
func TestOtherLaunches(t *testing.T) {
	r, insert := contentReader(t)
	on := func(n int, id string) []testutil.Event {
		return opens("app", "a", n, at(14, 10, 0), byID("content_id", id))
	}
	insert(
		on(40, "harbour-lights"), on(15, "salt-road"), on(16, "tin-whistle"), on(15, "https://example.com/films/1"),
		on(15, "days-old"), opens("app", "a", 1, at(9, 0, 0), byID("content_id", "days-old")),
		on(15, "dated-wrong"), arriving(at(14, 11, 0), opens("app", "slow-clock", 1, at(-10, 0, 0), byID("content_id", "dated-wrong"))),
		// None of these counts.
		on(40, "old"), opens("app", "a", 1, at(-20, 0, 0), byID("content_id", "old")),
		on(14, "too-few"), on(40, ""), on(15, strings.Repeat("x", maxContentIDBytes+1)),
		opens("app", "a", 15, at(13, 10, 0), byID("content_id", "the-day-before")),
		opens("app", "a", 15, at(14, 10, 0), byID("contentId", "other-property")),
		opens("another", "a", 15, at(14, 10, 0), byID("content_id", "other-project")),
		tagged(on(15, "website"), autoprop.PropPlatform, "web"),
		tagged(on(15, "robot"), autoprop.PropBot, "true"),
		ofKind("banner_impression", on(15, "only-shown")),
	)

	got, err := r.otherLaunches(t.Context(), "app", content{"content_id", "harbour-lights"}, at(14, 0, 0), at(15, 0, 0), at(-60, 0, 0), at(8, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got != 5 {
		t.Errorf("%d others, want 5", got)
	}
}

func TestSentIDs(t *testing.T) {
	r, insert := contentReader(t)
	on := func(prefix string, n int, id string) []testutil.Event {
		return opens("app", prefix, n, at(1, 9, 0), byID("content_id", id))
	}
	insert(
		// Five people, four of them twice, and one whose phone was offline until the next day ended.
		on("a", 4, "harbour-lights"), on("a", 4, "salt-road"), arriving(at(2, 23, 59), on("offline", 1, "salt-road")),
		// None of these sent a content_id that day.
		arriving(at(3, 0, 0), on("slow-clock", 1, "salt-road")),
		opens("app", "b", 1, at(0, 23, 59), byID("content_id", "salt-road")),
		opens("app", "c", 1, at(2, 0, 0), byID("content_id", "salt-road")),
		opens("app", "d", 1, at(1, 9, 0), byID("contentId", "salt-road")),
		on("e", 1, ""),
		opens("another", "f", 1, at(1, 9, 0), byID("content_id", "salt-road")),
		tagged(on("g", 1, "salt-road"), autoprop.PropPlatform, "web"),
		tagged(on("h", 1, "salt-road"), autoprop.PropBot, "true"),
		ofKind("banner_impression", on("i", 1, "salt-road")),
	)

	for atLeast, want := range map[int64]bool{5: true, 6: false} {
		got, err := r.sentIDs(t.Context(), "app", "content_id", at(1, 0, 0), at(2, 0, 0), atLeast)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("at least %d sent one = %t, want %t", atLeast, got, want)
		}
	}
}

func TestFirstOpened(t *testing.T) {
	r, insert := contentReader(t)
	insert(
		arriving(at(12, 1, 0), opens("app", "slow-clock", 1, at(11, 1, 0), byID("content_id", "harbour-lights"))),
		arriving(at(12, 3, 0), opens("app", "an-hour-late", 1, at(12, 2, 0), byID("content_id", "harbour-lights"))),
		opens("app", "a", 2, at(12, 3, 0), byID("content_id", "harbour-lights")),
		arriving(at(13, 0, 0), opens("app", "offline", 2, at(12, 5, 0), byID("content_id", "salt-road"))),
		ofKind("banner_impression", opens("app", "b", 1, at(11, 0, 0), byID("content_id", "harbour-lights"))),
		opens("app", "c", 1, at(11, 0, 0), byID("content_id", "another")),
	)

	for id, want := range map[string]time.Time{
		"harbour-lights": at(12, 3, 0),
		"salt-road":      at(12, 5, 0), // none arrived in time, so the earliest
	} {
		got, err := r.firstOpened(t.Context(), "app", content{"content_id", id}, at(8, 0, 0), at(15, 0, 0))
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(want) {
			t.Errorf("%s was first opened %v, want %v", id, got, want)
		}
	}
}

func TestContentName(t *testing.T) {
	r, insert := contentReader(t)
	named := func(idProperty, id, nameProperty, name string) map[string]string {
		return map[string]string{idProperty: id, nameProperty: name}
	}
	for _, tc := range []struct {
		name   string
		c      content
		events func(p string) []testutil.Event
		want   string
	}{
		{"fourteen sent it", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 14, at(14, 0, 0), named("content_id", "10452", "content_name", "Harbour Lights")),
				opens(p, "b", 5, at(14, 0, 0), byID("content_id", "10452")))
		}, ""},
		{"fifteen sent it", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "Harbour Lights"))
		}, "Harbour Lights"},
		{"the one most sent", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "Harbour Lights")),
				opens(p, "b", 16, at(14, 0, 0), named("content_id", "10452", "content_name", "Hafenlichter")))
		}, "Hafenlichter"},
		{"two, as many sent each", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "Harbour Lights")),
				opens(p, "b", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "Hafenlichter")))
		}, "Hafenlichter"},
		{"in our SDKs' spelling", content{"productId", "10452"}, func(p string) []testutil.Event {
			return slices.Concat(opens(p, "a", 15, at(14, 0, 0), named("productId", "10452", "productName", "Rain jacket")),
				opens(p, "b", 16, at(14, 0, 0), named("productId", "10452", "product_name", "RAINJACKET")))
		}, "Rain jacket"},
		{"another content's", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), named("content_id", "10453", "content_name", "Salt Road"))
		}, ""},
		{"a link", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "https://example.com"))
		}, ""},
		{"a line break", content{"content_id", "10452"}, func(p string) []testutil.Event {
			return opens(p, "a", 15, at(14, 0, 0), named("content_id", "10452", "content_name", "Harbour\nLights"))
		}, "HarbourLights"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insert(tc.events(tc.name))

			got, err := r.contentName(t.Context(), tc.name, tc.c, at(14, 0, 0), at(15, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("name = %q, want %q", got, tc.want)
			}
		})
	}
}
