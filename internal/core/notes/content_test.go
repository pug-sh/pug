package notes

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/autoprop"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// lights is the new content of the content launch tests.
var lights = byID("content_id", "harbour-lights")

// appDays gives project's app n visitors, reader-0 to reader-(n-1), on each March day from first to last. They all open
// "old" from 09:00 UTC, with its id in each of properties.
func appDays(project string, n, first, last int, properties ...string) []testutil.Event {
	old := make(map[string]string)
	for _, property := range properties {
		old[property] = "old"
	}
	var events []testutil.Event
	for d := first; d <= last; d++ {
		events = append(events, opens(project, "reader", n, at(d, 9, 0), old)...)
	}
	return events
}

func (f *fixture) contentOn() *Service {
	return f.service(Config{ContentLaunches: true})
}

// contentPass runs svc's pass at now, and returns what the content launch source did.
func contentPass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res["content_launch"]
}

// storedContent is a content launch note as stored.
type storedContent struct {
	id, groupKey, text, emoji, category string
	start, end                          time.Time
	details                             *annotationsv1.ContentLaunchDetails
}

// contentNotes returns the project's content launch notes that nobody deleted, oldest first.
func (f *fixture) contentNotes(t *testing.T, project string) []storedContent {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select id, group_key, text, emoji, category, start_time, end_time, details
		from annotations where project_id = $1 and origin = 'ORIGIN_CONTENT_LAUNCH' and delete_time is null order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedContent
	for rows.Next() {
		var (
			n       storedContent
			details []byte
		)
		if err := rows.Scan(&n.id, &n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.ContentLaunchDetails{}
		if err := protojson.Unmarshal(details, n.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// contentTexts returns the texts of the project's content launch notes, oldest first.
func (f *fixture) contentTexts(t *testing.T, project string) []string {
	t.Helper()
	var texts []string
	for _, n := range f.contentNotes(t, project) {
		texts = append(texts, n.text)
	}
	return texts
}

// Each case is a project of its own, whose app forty people a day use unless it says otherwise. So a quarter of a usual
// day is ten, and the bar is the fifteen that a note needs to name anything. One pass judges them all, late on March 14.
// Content first opened since March 8 is new.
func TestContentLaunchRule(t *testing.T) {
	const drew = "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day."
	usual := func(p string) []testutil.Event { return appDays(p, 40, -7, 14, "content_id") }
	open := func(p string, n int, props map[string]string) []testutil.Event {
		return opens(p, "reader", n, at(14, 10, 0), props)
	}
	cases := []struct {
		name   string
		events func(p string) []testutil.Event
		want   []string
	}{
		{"fifteen open it", func(p string) []testutil.Event { return slices.Concat(usual(p), open(p, 15, lights)) }, []string{drew}},
		{"fourteen do", func(p string) []testutil.Event { return slices.Concat(usual(p), open(p, 14, lights)) }, nil},
		{"a quarter of a usual day's 82, rounded up", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 82, -7, 14, "content_id"), open(p, 21, lights))
		}, []string{"New content harbour-lights drew 21 visitors on Mar 14, 26% of the app's that day."}},
		{"one under it", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 82, -7, 14, "content_id"), open(p, 20, lights))
		}, nil},
		// A hundred used it on seven of the fourteen days before, which is a usual day then.
		{"one under a quarter of 100", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, -1, "content_id"), appDays(p, 100, 0, 6, "content_id"), appDays(p, 40, 7, 14, "content_id"), open(p, 24, lights))
		}, nil},
		// The website's visitors aren't the app's.
		{"on an app beside a busy website", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, lights), everyDay(p, "web", 90, -6, 14))
		}, []string{drew}},
		{"on the website", func(p string) []testutil.Event {
			return slices.Concat(usual(p), tagged(open(p, 15, lights), autoprop.PropPlatform, "web"))
		}, nil},
		{"by robots", func(p string) []testutil.Event {
			return slices.Concat(usual(p), tagged(open(p, 15, lights), autoprop.PropBot, "true"))
		}, nil},
		{"only shown", func(p string) []testutil.Event {
			return slices.Concat(usual(p), ofKind("banner_impression", open(p, 15, lights)), ofKind("notification_received", open(p, 15, lights)))
		}, nil},
		{"with a name, as our SDKs send a product", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, 14, "productId"), open(p, 15, map[string]string{"productId": "10452", "productName": "Rain jacket"}))
		}, []string{`New product "Rain jacket" drew 15 visitors on Mar 14, 38% of the app's that day.`}},
		{"under two properties", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, 14, "content_id", "videoId"),
				open(p, 15, map[string]string{"content_id": "harbour-lights", "videoId": "harbour-lights"}))
		}, []string{drew}},
		{"first opened on March 8", func(p string) []testutil.Event {
			return slices.Concat(usual(p), opens(p, "early", 1, at(8, 0, 0), lights), open(p, 15, lights))
		}, []string{drew + " First opened on Mar 8."}},
		{"first opened on March 7", func(p string) []testutil.Event {
			return slices.Concat(usual(p), opens(p, "early", 1, at(7, 21, 0), lights), open(p, 15, lights))
		}, nil},
		{"opened 89 days before March 8", func(p string) []testutil.Event {
			return slices.Concat(usual(p), opens(p, "early", 1, at(8-89, 0, 0), lights), open(p, 15, lights))
		}, nil},
		// Looking further back takes too long, so pug calls it new.
		{"back after 91 days", func(p string) []testutil.Event {
			return slices.Concat(usual(p), opens(p, "early", 1, at(8-91, 0, 0), lights), open(p, 15, lights))
		}, []string{drew}},
		{"on a phone a month behind too", func(p string) []testutil.Event {
			return slices.Concat(usual(p), arriving(at(14, 11, 0), opens(p, "slow-clock", 1, at(-16, 11, 0), lights)), open(p, 15, lights))
		}, []string{drew}},
		// All of an app's content would look new in the first weeks after it began to send ids. Three weeks before March 14
		// is February 21.
		{"ids since February 22", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, -7), appDays(p, 40, -6, 14, "content_id"), open(p, 15, lights))
		}, nil},
		{"ids from five on February 21", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, 14), opens(p, "reader", 5, at(-7, 12, 0), byID("content_id", "old")), open(p, 15, lights))
		}, []string{drew}},
		{"ids from four then, who tried a version with them", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 40, -7, 14), opens(p, "reader", 4, at(-7, 12, 0), byID("content_id", "old")), open(p, 15, lights))
		}, nil},
		{"ids from five then, of an app that six hundred use", func(p string) []testutil.Event {
			return slices.Concat(appDays(p, 600, 0, 14), opens(p, "reader", 5, at(-7, 12, 0), byID("content_id", "old")), open(p, 150, lights))
		}, nil},
		{"two pieces of new content", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, lights), open(p, 20, byID("content_id", "salt-road")))
		}, []string{"New content salt-road drew 20 visitors on Mar 14, 50% of the app's that day."}},
		{"beside a bigger one last opened in January", func(p string) []testutil.Event {
			road := byID("content_id", "salt-road")
			return slices.Concat(usual(p), opens(p, "early", 1, at(8-60, 0, 0), road), open(p, 20, road), open(p, 15, lights))
		}, []string{drew}},
		// Anyone with the app's public key can send an id, so a note names none that isn't plain text.
		{"with an id of 100 characters", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, byID("content_id", strings.Repeat("n", 100))))
		}, []string{"New content " + strings.Repeat("n", 100) + " drew 15 visitors on Mar 14, 38% of the app's that day."}},
		{"with one of 101", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, byID("content_id", strings.Repeat("n", 101))))
		}, nil},
		{"with a link for an id", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, byID("content_id", "https://example.com")))
		}, nil},
		{"with a line break in its id", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 15, byID("content_id", "harbour\nlights")))
		}, nil},
		{"with a link for an id, beside other new content", func(p string) []testutil.Event {
			return slices.Concat(usual(p), open(p, 20, byID("content_id", "https://example.com")), open(p, 15, lights))
		}, []string{drew}},
	}

	f := newFixture(t)
	ids := make([]string, len(cases))
	var events []testutil.Event
	for i, tc := range cases {
		ids[i] = f.project(t, "")
		events = append(events, tc.events(ids[i])...)
	}
	f.insert(t, events...)
	contentPass(t, f.contentOn(), at(14, 23, 0))
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.contentTexts(t, ids[i]); !slices.Equal(got, tc.want) {
				t.Errorf("notes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContentBegunBar(t *testing.T) {
	for usual, want := range map[int64]int64{0: 5, 500: 5, 501: 6, 25_000: 250} {
		if got := (contentDay{usual: usual}).begunBar(); got != want {
			t.Errorf("with %d visitors on a usual day: %d, want %d", usual, got, want)
		}
	}
}

// In India, March 14 starts at 18:30 UTC on March 13.
func TestContentLaunchNote(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	f.insert(t, slices.Concat(
		appDays(p, 40, -7, 14, "content_id"),
		// A phone two hours behind dates its opening before anybody could.
		arriving(at(13, 20, 11), opens(p, "slow-clock", 1, at(13, 18, 40), byID("content_id", "10452"))),
		opens(p, "reader", 29, at(13, 20, 10), map[string]string{"content_id": "10452", "content_name": "Harbour Lights"}),
	)...)

	res := contentPass(t, f.contentOn(), at(14, 12, 0))
	if res.Candidates != 1 || res.Written != 1 {
		t.Errorf("result = %+v, want 1 candidate and 1 note", res)
	}
	got := f.contentNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	if want := `New content "Harbour Lights" drew 30 visitors on Mar 14, 73% of the app's that day.`; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	// The half hours of the first opening that came in time, and of the last.
	if start, end := at(13, 20, 0), at(13, 22, 30); !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("note spans [%s, %s), want [%s, %s)", n.start.UTC(), n.end.UTC(), start, end)
	}
	if n.groupKey != contentKey("10452") || n.emoji != contentEmoji || n.category != commonannotationsv1.Category_CATEGORY_TRAFFIC.String() {
		t.Errorf("group key %q, emoji %q, category %s", n.groupKey, n.emoji, n.category)
	}
	want := annotationsv1.ContentLaunchDetails_builder{
		IdProperty: proto.String("content_id"), ContentId: proto.String("10452"), DisplayName: proto.String("Harbour Lights"),
		FirstEventTime:      timestamppb.New(at(13, 20, 10)),
		PeakDayVisitorCount: proto.Int64(30), PeakDayStartTime: timestamppb.New(at(13, 18, 30)),
		PeakDayAppVisitorCount: proto.Int64(41), UsualDailyVisitorCount: proto.Int64(40),
	}.Build()
	if !proto.Equal(n.details, want) {
		t.Errorf("details = %v, want %v", n.details, want)
	}
}

func TestContentKey(t *testing.T) {
	key := contentKey("harbour-lights")
	if !strings.HasPrefix(key, "content:") || len(key) != len("content:")+32 {
		t.Errorf("contentKey = %q, want content: and 32 hex digits", key)
	}
	if key == contentKey("salt-road") {
		t.Error("two ids share a key")
	}
}

// The note of March 14 grows on each later day that draws enough, and keeps the busiest. A pass that finds nothing new
// writes nothing.
func TestContentLaunchGrows(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, appDays(p, 40, -7, 24, "content_id")...)
	svc := f.contentOn()
	step := func(day, hour int, want string, end time.Time) {
		t.Helper()
		contentPass(t, svc, at(day, hour, 0))
		got := f.contentNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("Mar %d: %d notes, want 1", day, len(got))
		}
		if got[0].text != want || !got[0].start.Equal(at(14, 10, 0)) || !got[0].end.Equal(end) {
			t.Errorf("Mar %d, %d:00: %q over [%s, %s), want %q until %s", day, hour, got[0].text, got[0].start.UTC(), got[0].end.UTC(), want, end)
		}
		if res := contentPass(t, svc, at(day, hour, 1)); res.Written != 0 || res.Extended != 0 {
			t.Errorf("Mar %d, %d:01: %+v, want nothing written", day, hour, res)
		}
	}

	f.insert(t, opens(p, "reader", 15, at(14, 10, 0), lights)...)
	step(14, 12, "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day.", at(14, 12, 0))
	f.insert(t, opens(p, "reader", 20, at(14, 16, 0), lights)...)
	step(14, 23, "New content harbour-lights drew 20 visitors on Mar 14, 50% of the app's that day.", at(14, 18, 0))

	// As many again, which is no busier.
	f.insert(t, opens(p, "reader", 20, at(15, 10, 0), lights)...)
	step(15, 23, "New content harbour-lights drew 20 visitors on Mar 14, 50% of the app's that day.", at(15, 12, 0))
	// More, with a name.
	f.insert(t, opens(p, "reader", 30, at(16, 10, 0), map[string]string{"content_id": "harbour-lights", "content_name": "Harbour Lights"})...)
	best := `New content "Harbour Lights" drew 30 visitors on Mar 16, 75% of the app's that day. First opened on Mar 14.`
	step(16, 23, best, at(16, 12, 0))
	// Too few.
	f.insert(t, opens(p, "reader", 14, at(17, 10, 0), lights)...)
	step(17, 23, best, at(16, 12, 0))
	// The last of its seven days, and the day after.
	f.insert(t, opens(p, "reader", 15, at(20, 10, 0), lights)...)
	step(20, 23, best, at(20, 12, 0))
	f.insert(t, opens(p, "reader", 40, at(21, 10, 0), lights)...)
	step(21, 23, best, at(20, 12, 0))
}

// Most visitors of an app can send an id under one property today and another tomorrow. It is one piece of content still.
func TestContentLaunchKeepsItsNoteUnderAnotherProperty(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	both := map[string]string{"content_id": "harbour-lights", "contentId": "harbour-lights"}
	f.insert(t, slices.Concat(appDays(p, 40, -7, 14, "content_id", "contentId"), opens(p, "reader", 15, at(14, 10, 0), both),
		appDays(p, 40, 15, 15, "contentId"), opens(p, "reader", 20, at(15, 10, 0), byID("contentId", "harbour-lights")))...)
	svc := f.contentOn()
	for _, step := range []struct {
		day      int
		property string
		visitors int64
	}{{14, "content_id", 15}, {15, "contentId", 20}} {
		contentPass(t, svc, at(step.day, 23, 0))
		got := f.contentNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("Mar %d: %d notes, want 1", step.day, len(got))
		}
		if d := got[0].details; d.GetIdProperty() != step.property || d.GetPeakDayVisitorCount() != step.visitors {
			t.Errorf("Mar %d: %s with %d visitors, want %s with %d", step.day, d.GetIdProperty(), d.GetPeakDayVisitorCount(), step.property, step.visitors)
		}
	}
}

// A read can come to a replica that doesn't have the last events yet, unlike the one that counted the day's visitors.
func TestContentLaunchWithoutItsFirstOpening(t *testing.T) {
	f := newFixture(t)
	p := Project{ID: f.project(t, ""), Loc: time.UTC}
	f.insert(t, appDays(p.ID, 40, -7, 14, "content_id")...)
	d := contentDay{start: at(14, 0, 0), until: at(14, 23, 0), app: 40, usual: 40}
	o := opened{property: "content_id", id: "harbour-lights", visitors: 15, first: at(14, 10, 0), last: at(14, 12, 0)}
	var res Result
	if err := f.contentOn().noteContent(t.Context(), reader{ch: f.ch.Conn, now: d.until}, p, d, []opened{o}, &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Candidates: 1, Skipped: 1}); res != want {
		t.Errorf("%+v, want %+v", res, want)
	}
	if got := f.contentTexts(t, p.ID); len(got) > 0 {
		t.Errorf("notes = %q, want none", got)
	}
}

// A project gets one new note a day, and the next day another may come.
func TestContentLaunchOneADay(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	road := byID("content_id", "salt-road")
	f.insert(t, slices.Concat(appDays(p, 40, -7, 15, "content_id"), opens(p, "reader", 15, at(14, 10, 0), lights))...)
	svc := f.contentOn()
	contentPass(t, svc, at(14, 13, 0))

	f.insert(t, opens(p, "reader", 30, at(14, 15, 0), road)...)
	if res := contentPass(t, svc, at(14, 23, 0)); res != (Result{}) {
		t.Errorf("a pass on a day with a note: %+v, want no other content judged", res)
	}
	first := "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day."
	if got := f.contentTexts(t, p); !slices.Equal(got, []string{first}) {
		t.Errorf("notes of March 14 = %q, want %q alone", got, first)
	}

	f.insert(t, opens(p, "reader", 20, at(15, 10, 0), road)...)
	first += " 1 other new one drew 15 visitors or more."
	second := "New content salt-road drew 20 visitors on Mar 15, 50% of the app's that day. First opened on Mar 14."
	// The second pass finds the 30 of the day before again, and that day isn't in the note.
	for _, now := range []time.Time{at(15, 22, 0), at(15, 23, 0)} {
		contentPass(t, svc, now)
		if got := f.contentTexts(t, p); !slices.Equal(got, []string{first, second}) {
			t.Errorf("at %s: notes = %q, want %q and %q", now, got, first, second)
		}
	}
}

// A pass that lost its lock can run on beside the next one, and each can find other content ahead.
func TestContentLaunchOneADayForTwoPasses(t *testing.T) {
	f := newFixture(t)
	p := Project{ID: f.project(t, ""), Loc: time.UTC}
	f.insert(t, slices.Concat(appDays(p.ID, 40, -7, 14, "content_id"), opens(p.ID, "reader", 15, at(14, 10, 0), lights))...)
	svc := f.contentOn()
	contentPass(t, svc, at(14, 13, 0))

	f.insert(t, opens(p.ID, "reader", 30, at(14, 15, 0), byID("content_id", "salt-road"))...)
	d := contentDay{start: at(14, 0, 0), until: at(14, 23, 0), app: 40, usual: 40}
	var res Result
	// It read the project's notes before the first pass wrote one: none.
	if err := svc.contentOnDay(t.Context(), reader{ch: f.ch.Conn, now: d.until}, p, d, nil, &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Candidates: 1, Skipped: 1}); res != want {
		t.Errorf("%+v, want %+v", res, want)
	}
	if got, want := f.contentTexts(t, p.ID), "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day."; !slices.Equal(got, []string{want}) {
		t.Errorf("notes = %q, want %q alone", got, want)
	}
}

// Kathmandu's midnight is at 18:15 UTC and its days start at 18:00, and so does the note of content first opened at 0:05.
// It is that day's one note, and the day before has its own.
func TestContentLaunchOneADayInKathmandu(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kathmandu")
	f.insert(t, slices.Concat(appDays(p, 40, -7, 15, "content_id"), opens(p, "reader", 15, at(14, 10, 0), lights),
		opens(p, "reader", 20, at(14, 18, 20), byID("content_id", "salt-road")),
		opens(p, "reader", 30, at(15, 10, 0), byID("content_id", "tin-whistle")))...)
	svc := f.contentOn()
	for _, now := range []time.Time{at(14, 17, 0), at(14, 21, 0), at(15, 17, 0)} {
		contentPass(t, svc, now)
	}
	want := []string{
		"New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day.",
		"New content salt-road drew 20 visitors on Mar 15, 50% of the app's that day.",
	}
	if got := f.contentTexts(t, p); !slices.Equal(got, want) {
		t.Fatalf("notes = %q, want %q", got, want)
	}
	if got, want := f.contentNotes(t, p)[1].start, at(14, 18, 0); !got.Equal(want) {
		t.Errorf("the second note starts at %s, want %s", got, want)
	}
}

// Someone deleted the note, so neither it nor another of that day comes back.
func TestDeletedContentLaunchStaysAway(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, slices.Concat(appDays(p, 40, -7, 15, "content_id"), opens(p, "reader", 20, at(14, 10, 0), lights))...)
	svc := f.contentOn()
	contentPass(t, svc, at(14, 13, 0))
	if _, err := f.pg.Exec(t.Context(), "update annotations set delete_time = now() where project_id = $1", p); err != nil {
		t.Fatal(err)
	}

	f.insert(t, slices.Concat(opens(p, "reader", 15, at(14, 15, 0), byID("content_id", "salt-road")), opens(p, "reader", 30, at(15, 10, 0), lights))...)
	for _, now := range []time.Time{at(14, 23, 0), at(15, 23, 0)} {
		contentPass(t, svc, now)
		if got := f.contentTexts(t, p); got != nil {
			t.Errorf("at %s: notes = %q, want none", now, got)
		}
	}
	if n := f.countNotes(t, p); n != 1 {
		t.Errorf("%d notes stored, want the deleted one", n)
	}
}

// Yesterday's last visitors came after its last pass.
func TestContentLaunchOfYesterday(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, slices.Concat(appDays(p, 40, -7, 14, "content_id"), opens(p, "reader", 15, at(14, 22, 0), lights))...)
	contentPass(t, f.contentOn(), at(15, 0, 5))
	if got, want := f.contentTexts(t, p), "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day."; !slices.Equal(got, []string{want}) {
		t.Errorf("notes = %q, want %q", got, want)
	}
}

// Switched off, no note keeps what a pass found, so only the passes right after a day's end judge anything, and only that
// day.
func TestContentLaunchSwitchOffWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	today := opens(p, "reader", 15, at(15, 0, 1), byID("content_id", "salt-road"))
	for i := range today {
		today[i].OccurTime = at(15, 0, 1) // enough of them before the first pass
	}
	f.insert(t, slices.Concat(appDays(p, 40, -7, 14, "content_id"), opens(p, "reader", 15, at(14, 10, 0), lights), today)...)
	svc := f.service(Config{PageLaunches: true})
	for _, step := range []struct {
		now  time.Time
		want Result
	}{
		{at(14, 23, 0), Result{}},
		{at(15, 0, 5), Result{Candidates: 1, Written: 1}},
		{at(15, 0, 10), Result{}},
	} {
		if res := contentPass(t, svc, step.now); res != step.want {
			t.Errorf("at %s: %+v, want %+v", step.now, res, step.want)
		}
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}
