package notes

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// sourceNow is when most traffic source tests' pass runs.
var sourceNow = at(4, 20, 5)

// at is 2026-03-d hh:mm UTC; a d out of March's range normalizes, so Mar 0 is
// Feb 28.
func at(d, hh, mm int) time.Time { return time.Date(2026, 3, d, hh, mm, 0, 0, time.UTC) }

// visits gives n distinct visitors, prefix-0 to prefix-(n-1), one page view
// each on example.com, evenly over [from, from+over), from referrer unless it
// is empty.
func visits(project, prefix string, n int, from time.Time, over time.Duration, referrer string) []testutil.Event {
	events := make([]testutil.Event, n)
	for i := range events {
		auto := map[string]string{
			autoprop.PropPlatform:    "web",
			attribution.PropHostname: "example.com",
		}
		if referrer != "" {
			auto[attribution.PropReferrerDomain] = referrer
		}
		events[i] = testutil.Event{
			EventID:    uuid.NewString(),
			ProjectID:  project,
			DistinctID: fmt.Sprintf("%s-%d", prefix, i),
			Kind:       "page_view",
			SessionID:  uuid.NewString(),
			Auto:       auto,
			OccurTime:  from.Add(over * time.Duration(i) / time.Duration(n)),
		}
	}
	return events
}

// onDay gives n visitors from referrer over 08:00 to 20:00 UTC on March d,
// each new to the project.
func onDay(project string, n, d int, referrer string) []testutil.Event {
	return visits(project, fmt.Sprintf("%d-%s", d, referrer), n, at(d, 8, 0), 12*time.Hour, referrer)
}

// quiet is a project's other traffic: one visitor a day with no referrer, at
// noon UTC from Jan 20 to Mar 7, so that every day of a pass's history counts.
func quiet(project string) []testutil.Event {
	var events []testutil.Event
	for d := -39; d <= 7; d++ {
		events = append(events, visits(project, fmt.Sprintf("quiet%d", d), 1, at(d, 12, 0), time.Minute, "")...)
	}
	return events
}

// newSources gives n referrers, named after prefix, visitors visitors each on March d.
func newSources(project, prefix string, n, visitors, d int) []testutil.Event {
	var events []testutil.Event
	for i := range n {
		events = append(events, onDay(project, visitors, d, fmt.Sprintf("%s%03d.example.net", prefix, i))...)
	}
	return events
}

// regulars gives a project whose first page view was on Mar 2 n referrers that bring it visitors visitors each on
// Mar 3 and again on Mar 4, so none of them surges.
func regulars(project string, n, visitors int) []testutil.Event {
	return slices.Concat(visits(project, "first", 1, at(2, 12, 0), time.Minute, ""),
		newSources(project, "regular", n, visitors, 3), newSources(project, "regular", n, visitors, 4))
}

// tagged sets the auto property key to value on each event.
func tagged(events []testutil.Event, key, value string) []testutil.Event {
	for _, e := range events {
		e.Auto[key] = value
	}
	return events
}

// landings gives n visitors from news.example.com, prefix-0 to prefix-(n-1),
// each landing on path over 08:00 to 20:00 UTC on March d.
func landings(project, prefix string, n, d int, path string) []testutil.Event {
	return tagged(visits(project, prefix, n, at(d, 8, 0), 12*time.Hour, "news.example.com"), attribution.PropPathname, path)
}

// thenOpen gives the page view that each of landed's visitors sends for path a minute later in the same session. Its
// referrer is still the outside one, as on a single-page site, where a route change leaves document.referrer as it was.
func thenOpen(landed []testutil.Event, path string) []testutil.Event {
	events := slices.Clone(landed)
	for i := range events {
		events[i].EventID = uuid.NewString()
		events[i].Auto = maps.Clone(events[i].Auto)
		events[i].Auto[attribution.PropPathname] = path
		events[i].OccurTime = events[i].OccurTime.Add(time.Minute)
	}
	return events
}

// withCampaign sets each event's campaign: its UTM campaign, source and medium.
func withCampaign(events []testutil.Event, name, source, medium string) []testutil.Event {
	events = tagged(events, attribution.PropUTMCampaign, name)
	events = tagged(events, attribution.PropUTMSource, source)
	return tagged(events, attribution.PropUTMMedium, medium)
}

// insert seeds events; the 30-minute rollup's view fills as they go in.
func (f *fixture) insert(t *testing.T, events ...testutil.Event) {
	t.Helper()
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, events...)
}

// sourceProject seeds a project in zone with its other traffic.
func (f *fixture) sourceProject(t *testing.T, zone string) string {
	t.Helper()
	id := f.project(t, zone)
	f.insert(t, quiet(id)...)
	return id
}

// on is f's Service with the traffic source switch on.
func (f *fixture) on() *Service {
	return f.service(Config{TrafficSources: true})
}

// sourcePass runs svc's pass at now, and returns what the traffic source did.
func sourcePass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res["traffic_source"]
}

// storedSource is a traffic source note as stored.
type storedSource struct {
	id, groupKey, text string
	start, end         time.Time
	deleted            bool
	details            *annotationsv1.TrafficSourceDetails
}

// sourceNotes returns the project's traffic source notes, dismissed ones too,
// oldest first.
func (f *fixture) sourceNotes(t *testing.T, project string) []storedSource {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select id, group_key, text, start_time, end_time, delete_time is not null, details
		from annotations where project_id = $1 and origin = 'ORIGIN_TRAFFIC_SOURCE' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedSource
	for rows.Next() {
		var (
			n       storedSource
			details []byte
		)
		if err := rows.Scan(&n.id, &n.groupKey, &n.text, &n.start, &n.end, &n.deleted, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.TrafficSourceDetails{}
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

// notesOf returns those of notes that are domain's.
func notesOf(notes []storedSource, domain string) []storedSource {
	var out []storedSource
	for _, n := range notes {
		if n.groupKey == sourceKey(domain) {
			out = append(out, n)
		}
	}
	return out
}

// checkSpan fails unless n spans [start, end).
func checkSpan(t *testing.T, n storedSource, start, end time.Time) {
	t.Helper()
	if !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("note spans [%s, %s), want [%s, %s)", n.start.UTC(), n.end.UTC(), start, end)
	}
}

func TestNewDomainIsNotedFromFifteen(t *testing.T) {
	f := newFixture(t)
	noted, unnoted := f.sourceProject(t, ""), f.sourceProject(t, "")
	f.insert(t, append(onDay(noted, 20, 4, "news.example.com"), onDay(unnoted, 14, 4, "news.example.com")...)...)

	res := sourcePass(t, f.on(), sourceNow)
	if res.Candidates != 1 || res.Written != 1 {
		t.Errorf("result = %+v, want 1 candidate, 1 written", res)
	}
	if got := f.sourceNotes(t, unnoted); len(got) != 0 {
		t.Errorf("14 visitors made %d notes, want none", len(got))
	}
	got := f.sourceNotes(t, noted)
	if len(got) != 1 {
		t.Fatalf("20 visitors made %d notes, want 1", len(got))
	}
	n := got[0]
	// One visitor every 36 minutes from 08:00, the last at 19:24.
	checkSpan(t, n, at(4, 8, 0), at(4, 19, 30))
	if want := "20 visitors from news.example.com on Mar 4, usually none."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if n.groupKey != "referrer:news.example.com" {
		t.Errorf("group key = %q", n.groupKey)
	}
	d := n.details
	if d.GetReferrerDomain() != "news.example.com" || d.GetVisitorCount() != 20 || d.GetPeakDayVisitorCount() != 20 ||
		d.GetDayCount() != 1 || d.GetUsualDailyVisitors() != 0 {
		t.Errorf("details = %v", d)
	}
}

// A note other than a burst note spans a minute at least
// (annotations_span_length), so a surge that starts in the half hour a pass
// runs early in waits for the next pass.
func TestNewNoteWaitsOutItsFirstMinute(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	start := at(4, 20, 0)
	f.insert(t, visits(p, "early", 20, start, 15*time.Second, "news.example.com")...)

	if res := sourcePass(t, f.on(), start.Add(20*time.Second)); res.Candidates != 1 || res.Written != 0 {
		t.Errorf("the pass 20 s into the half hour = %+v, want 1 candidate, none written", res)
	}
	if got := f.sourceNotes(t, p); len(got) != 0 {
		t.Fatalf("the pass 20 s into the half hour made %d notes, want none", len(got))
	}
	sourcePass(t, f.on(), start.Add(5*time.Minute))
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("the next pass made %d notes, want 1", len(got))
	}
	checkSpan(t, got[0], start, start.Add(5*time.Minute))
}

func TestUsualDayOfTenNeedsFifty(t *testing.T) {
	f := newFixture(t)
	under, over := f.sourceProject(t, ""), f.sourceProject(t, "")
	var events []testutil.Event
	for _, p := range []string{under, over} {
		for d := -24; d <= 3; d++ { // Feb 4 to Mar 3
			events = append(events, onDay(p, 10, d, "forum.example.com")...)
		}
	}
	events = append(events, onDay(under, 40, 4, "forum.example.com")...)
	events = append(events, onDay(over, 60, 4, "forum.example.com")...)
	f.insert(t, events...)

	sourcePass(t, f.on(), sourceNow)
	if got := f.sourceNotes(t, under); len(got) != 0 {
		t.Errorf("40 visitors made %d notes, want none", len(got))
	}
	got := f.sourceNotes(t, over)
	if len(got) != 1 {
		t.Fatalf("60 visitors made %d notes, want 1", len(got))
	}
	if want := "60 visitors from forum.example.com on Mar 4, usually about 10 a day."; got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

func TestOwnHostnamesSearchAndEmptyAreNotSources(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	events := quiet(p)
	for _, referrer := range []string{"example.com", "google.com", ""} {
		events = append(events, onDay(p, 20, 4, referrer)...)
	}
	f.insert(t, tagged(events, attribution.PropHostname, "www.example.com")...)

	res := sourcePass(t, f.on(), sourceNow)
	if res.Candidates != 2 || res.Skipped != 2 || res.Written != 0 {
		t.Errorf("result = %+v, want 2 candidates, both skipped", res)
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

// A DNS name may end in a dot, and ingest keeps it in a referrer domain and in
// a hostname: example.com. is still the project's own site, and google.com.
// still a search engine.
func TestTrailingDotsKeepTheExclusions(t *testing.T) {
	f := newFixture(t)
	dottedReferrers, dottedHost := f.project(t, ""), f.project(t, "")
	events := quiet(dottedReferrers)
	for _, referrer := range []string{"example.com.", "google.com."} {
		events = append(events, onDay(dottedReferrers, 20, 4, referrer)...)
	}
	f.insert(t, events...)
	f.insert(t, tagged(append(quiet(dottedHost), onDay(dottedHost, 20, 4, "example.com")...),
		attribution.PropHostname, "www.example.com.")...)

	res := sourcePass(t, f.on(), sourceNow)
	if res.Candidates != 3 || res.Skipped != 3 || res.Written != 0 {
		t.Errorf("result = %+v, want 3 candidates, all skipped", res)
	}
	for _, p := range []string{dottedReferrers, dottedHost} {
		if n := f.countNotes(t, p); n != 0 {
			t.Errorf("%d notes, want none", n)
		}
	}
}

// A hostname the project had a page on at any time in the 28 days is its own, such as an old site's that now sends its
// visitors on.
func TestOwnHostnameFromEarlierIsNotASource(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, tagged(visits(p, "old", 1, at(-20, 9, 0), time.Minute, ""), attribution.PropHostname, "old.example.net")...)
	f.insert(t, onDay(p, 20, 4, "old.example.net")...)

	if res := sourcePass(t, f.on(), sourceNow); res.Candidates != 1 || res.Skipped != 1 || res.Written != 0 {
		t.Errorf("result = %+v, want 1 candidate, skipped", res)
	}
}

func TestSurgeOverTwoDaysIsOneNote(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 4, "social.example.com"), onDay(p, 20, 5, "social.example.com")...)...)

	svc := f.on()
	first := sourcePass(t, svc, sourceNow)
	second := sourcePass(t, svc, at(5, 20, 5))
	// The second pass writes the first day's last counts, then the second day.
	if first.Written != 1 || second.Extended != 2 || second.Written != 0 {
		t.Errorf("results = %+v then %+v, want written, then extended twice", first, second)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	checkSpan(t, n, at(4, 8, 0), at(5, 19, 30))
	if want := "40 visitors from social.example.com, Mar 4 to 5, usually none."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetDayCount() != 2 || d.GetVisitorCount() != 40 || d.GetPeakDayVisitorCount() != 20 {
		t.Errorf("details = %v, want 2 days, 40 visitors, a peak day of 20", d)
	}
}

// A surge that passes the rule in its day's last minutes, after that day's last
// pass, is noted by the next day's first.
func TestSurgeLateInTheDayIsNoted(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "evening", 14, at(4, 22, 0), time.Hour, "news.example.com")...)
	svc := f.on()
	if res := sourcePass(t, svc, at(4, 23, 55)); res.Candidates != 0 {
		t.Errorf("14 visitors: result = %+v, want no candidate", res)
	}

	f.insert(t, visits(p, "last", 1, at(4, 23, 56), time.Minute, "news.example.com")...)
	if res := sourcePass(t, svc, at(5, 0, 0)); res.Written != 1 {
		t.Errorf("the 15th visitor: result = %+v, want 1 written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	checkSpan(t, n, at(4, 22, 0), at(5, 0, 0))
	if want := "15 visitors from news.example.com on Mar 4, usually none."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetDayCount() != 1 || d.GetPeakDayVisitorCount() != 15 {
		t.Errorf("details = %v, want 1 day and a peak day of 15", d)
	}
}

// The visitors after a day's last pass join its note the next day, once.
func TestNoteTakesItsDaysLastVisitors(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "evening", 20, at(4, 22, 0), 110*time.Minute, "news.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(4, 23, 55))
	f.insert(t, visits(p, "last", 2, at(4, 23, 56), 2*time.Minute, "news.example.com")...)

	if res := sourcePass(t, svc, at(5, 0, 5)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("the next day's first pass: result = %+v, want 1 extended", res)
	}
	if res := sourcePass(t, svc, at(5, 0, 10)); res.Extended != 0 || res.Written != 0 {
		t.Errorf("the pass after it: result = %+v, want nothing written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	checkSpan(t, got[0], at(4, 22, 0), at(5, 0, 0))
	if d := got[0].details; d.GetVisitorCount() != 22 || d.GetPeakDayVisitorCount() != 22 || d.GetDayCount() != 1 {
		t.Errorf("details = %v, want 22 visitors, a peak day of 22 and 1 day", d)
	}
}

// Only yesterday and today are judged: an older surge that no pass saw gets no
// note.
func TestSurgeTwoDaysAgoIsNotNoted(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)
	if res := sourcePass(t, f.on(), at(6, 0, 0)); res.Candidates != 0 {
		t.Errorf("result = %+v, want no candidate", res)
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

// Visitors can come between a pass's read of the day and its read of the note's
// span. A note of one day never has more visitors than its peak day.
func TestPeakDayIsNeverUnderItsNotesVisitors(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 25, 4, "news.example.com")...)
	// The day's read saw 20 of the 25.
	c := surge{projectID: p, domain: "news.example.com", visitors: 20}
	var res Result
	if err := f.on().noteSource(t.Context(), reader{ch: f.ch.Conn, now: sourceNow}, zoneProjects{loc: time.UTC}, dayStarts(time.UTC, sourceNow, historyDays+1), sourceNow, c, &res); err != nil {
		t.Fatal(err)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if d := got[0].details; d.GetVisitorCount() != 25 || d.GetPeakDayVisitorCount() != 25 {
		t.Errorf("details = %v, want 25 visitors and a peak day of 25", d)
	}
}

// ClickHouse can fail a query after it has sent the row.
func TestTopReportsAnErrorAfterItsRow(t *testing.T) {
	f := newFixture(t)
	var value string
	var ok uint8
	// One block a row, and 0.3 seconds between them: the second one fails.
	found, err := (reader{ch: f.ch.Conn}).top(t.Context(), `select toString(number), throwIf(number = 1, 'late failure')
		from numbers(2) where sleepEachRow(0.3) = 0 settings max_block_size = 1`, nil, &value, &ok)
	if err == nil || !strings.Contains(err.Error(), "late failure") {
		t.Errorf("top = %v, %v with value %q; want the late failure", found, err, value)
	}
}

func TestQuietDayBetweenSurgesMakesTwoNotes(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 3, "social.example.com"), onDay(p, 20, 5, "social.example.com")...)...)

	svc := f.on()
	for d := 3; d <= 5; d++ {
		sourcePass(t, svc, at(d, 20, 5))
	}
	got := f.sourceNotes(t, p)
	if len(got) != 2 {
		t.Fatalf("%d notes, want 2", len(got))
	}
	checkSpan(t, got[0], at(3, 8, 0), at(3, 19, 30))
	checkSpan(t, got[1], at(5, 8, 0), at(5, 19, 30))
}

// A surge that lasts into its day's last half hour ends its note at midnight, where the quiet day starts.
func TestQuietDayAfterASurgeToMidnightMakesTwoNotes(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(visits(p, "evening", 20, at(3, 20, 0), 4*time.Hour, "social.example.com"),
		onDay(p, 20, 5, "social.example.com")...)...)

	svc := f.on()
	for d := 4; d <= 5; d++ {
		sourcePass(t, svc, at(d, 20, 5))
	}
	got := f.sourceNotes(t, p)
	if len(got) != 2 {
		t.Fatalf("%d notes, want 2", len(got))
	}
	checkSpan(t, got[0], at(3, 20, 0), at(4, 0, 0))
	checkSpan(t, got[1], at(5, 8, 0), at(5, 19, 30))
}

// A note ends minutes into a day when no pass after the one that wrote it moves its end, as when they fail. The domain
// had visitors that day all the same, so its next day is the same surge.
func TestNoteThatEndedMinutesIntoADayRunsOn(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "midnight", 15, at(4, 0, 0), 4*time.Minute, "social.example.com")...)
	f.insert(t, onDay(p, 20, 5, "social.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(4, 0, 5))

	// The next day's pass fails on yesterday, which would move the end, and judges today.
	now := at(5, 20, 5)
	var res Result
	if err := svc.sourcesOnDay(t.Context(), reader{ch: f.ch.Conn}, zoneProjects{loc: time.UTC, ids: []string{p}},
		dayStarts(time.UTC, now, historyDays+1), now, &res); err != nil {
		t.Fatal(err)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	checkSpan(t, got[0], at(4, 0, 0), at(5, 19, 30))
}

// Visitors whose events arrive late, inside the span a note already has, still reach its counts and text.
func TestNoteCountsVisitorsWhoArriveLate(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 4, "social.example.com"), onDay(p, 16, 5, "social.example.com")...)...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)
	sourcePass(t, svc, at(5, 20, 5))

	// Six more on Mar 4, yesterday by now, and none in a half hour that would move the note's end.
	f.insert(t, visits(p, "late", 6, at(4, 9, 0), time.Hour, "social.example.com")...)
	if res := sourcePass(t, svc, at(5, 20, 10)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("the pass after they arrived: result = %+v, want 1 extended", res)
	}
	if res := sourcePass(t, svc, at(5, 20, 15)); res.Extended != 0 || res.Written != 0 {
		t.Errorf("the pass after it: result = %+v, want nothing written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	checkSpan(t, n, at(4, 8, 0), at(5, 19, 30))
	if want := "42 visitors from social.example.com, Mar 4 to 5, usually none."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetVisitorCount() != 42 || d.GetPeakDayVisitorCount() != 26 || d.GetDayCount() != 2 {
		t.Errorf("details = %v, want 42 visitors, a peak day of 26 and 2 days", d)
	}
}

// From a surge's second day a pass judges both of its days, and what came since the last pass is on the second.
func TestRunningNoteIsWrittenOnceAPass(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 30, 4, "social.example.com")...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)

	for i := range 3 {
		f.insert(t, visits(p, fmt.Sprintf("part%d", i), 20, at(5, 9, 5*i), 4*time.Minute, "social.example.com")...)
		if res := sourcePass(t, svc, at(5, 9, 5*i+5)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("pass %d of the second day: result = %+v, want 1 extended", i+1, res)
		}
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	checkSpan(t, got[0], at(4, 8, 0), at(5, 9, 15))
	if d := got[0].details; d.GetVisitorCount() != 90 || d.GetPeakDayVisitorCount() != 60 || d.GetDayCount() != 2 {
		t.Errorf("details = %v, want 90 visitors, a peak day of 60 and 2 days", d)
	}
}

// A day before the note's first isn't the note's, however many visitors it had: a pass that failed on yesterday still
// notes today, and the next one then finds that note when it judges yesterday.
func TestDayBeforeANoteIsNotItsPeak(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 5, "social.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(5, 20, 5))

	f.insert(t, onDay(p, 30, 4, "social.example.com")...)
	if res := sourcePass(t, svc, at(5, 20, 10)); res.Extended != 0 || res.Written != 0 {
		t.Errorf("result = %+v, want nothing written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	checkSpan(t, got[0], at(5, 8, 0), at(5, 19, 30))
	if d := got[0].details; d.GetVisitorCount() != 20 || d.GetPeakDayVisitorCount() != 20 || d.GetDayCount() != 1 {
		t.Errorf("details = %v, want 20 visitors, a peak day of 20 and 1 day", d)
	}
}

// Past 20 surges on a day, a project's busiest have the notes. Another project's places are its own.
func TestAProjectsBusiestTwentySourcesAreNoted(t *testing.T) {
	f := newFixture(t)
	p, other := f.sourceProject(t, ""), f.sourceProject(t, "")
	var events []testutil.Event
	for i := range 21 {
		// The first in name order has the fewest visitors, and the search engine and its own hostname the most.
		n := 16
		if i == 0 {
			n = 15
		}
		events = append(events, onDay(p, n, 4, fmt.Sprintf("blog%02d.example.net", i))...)
	}
	events = append(events, onDay(p, 40, 4, "google.com")...)
	events = append(events, onDay(p, 40, 4, "example.com")...)
	events = append(events, onDay(other, 15, 4, "blog00.example.net")...)
	f.insert(t, events...)

	if res := sourcePass(t, f.on(), sourceNow); res.Written != 21 {
		t.Errorf("result = %+v, want 21 written", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 20 {
		t.Errorf("%d notes on the project with 21 sources, want 20", len(got))
	}
	for _, n := range got {
		if n.groupKey == sourceKey("blog00.example.net") {
			t.Error("the source with the fewest visitors got a note")
		}
	}
	if n := len(f.sourceNotes(t, other)); n != 1 {
		t.Errorf("%d notes on the other project, want 1", n)
	}
}

// Busy referrers that bring as many visitors every day don't keep a new one from its note.
func TestRegularSourcesTakeNoPlaces(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(regulars(p, 20, 20), onDay(p, 18, 4, "news.example.com")...)...)

	sourcePass(t, f.on(), sourceNow)
	if got := f.sourceNotes(t, p); len(got) != 1 || len(notesOf(got, "news.example.com")) != 1 {
		t.Errorf("notes = %+v, want one, of news.example.com", got)
	}
}

// The places are the day's, not each pass's, so domains made up through the day can't fill a chart.
func TestTheDaysPassesShareItsPlaces(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	svc := f.on()
	for i, want := range []int{12, 20, 20} {
		f.insert(t, newSources(p, fmt.Sprintf("wave%d-", i), 12, 16+i, 4)...)
		sourcePass(t, svc, sourceNow.Add(time.Duration(i)*5*time.Minute))
		if got := len(f.sourceNotes(t, p)); got != want {
			t.Errorf("after pass %d: %d notes, want %d", i+1, got, want)
		}
	}
}

func TestTheNextDayHasPlacesOfItsOwn(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(newSources(p, "tuesday", 20, 16, 4), newSources(p, "wednesday", 20, 16, 5)...)...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)
	sourcePass(t, svc, at(5, 20, 5))
	if got := len(f.sourceNotes(t, p)); got != 40 {
		t.Errorf("%d notes over two days, want 40", got)
	}
}

// A note that covers part of the day goes on growing, however many busier sources surge after it.
func TestNotedSourceKeepsItsPlace(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "morning", 16, at(4, 8, 0), time.Hour, "news.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(4, 9, 5))

	f.insert(t, visits(p, "later", 4, at(4, 10, 0), time.Hour, "news.example.com")...)
	f.insert(t, newSources(p, "blog", 20, 30, 4)...)
	sourcePass(t, svc, sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 20 {
		t.Errorf("%d notes, want 20", len(got))
	}
	news := notesOf(got, "news.example.com")
	if len(news) != 1 {
		t.Fatalf("%d notes of news.example.com, want 1", len(news))
	}
	if n := news[0].details.GetVisitorCount(); n != 20 {
		t.Errorf("its note has %d visitors, want all 20", n)
	}
}

// A surge that runs on from the day before comes before new ones, though they are busier.
func TestRunningSourceComesBeforeNewOnes(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 4, "social.example.com"), onDay(p, 15, 5, "social.example.com")...)...)
	f.insert(t, newSources(p, "blog", 20, 16, 5)...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)

	// It is extended with the first day's last counts, then with the second day.
	if res := sourcePass(t, svc, at(5, 20, 5)); res.Extended != 2 || res.Written != 19 || res.Skipped != 1 {
		t.Errorf("result = %+v, want 2 extended, 19 written and 1 skipped", res)
	}
}

// A surge without a place is a note someone may look for, so the log counts them, once a project and day.
func TestSurgesWithoutAPlaceAreLogged(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, newSources(p, "blog", 23, 16, 4)...)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	if res := sourcePass(t, f.on(), sourceNow); res.Written != 20 || res.Skipped != 3 {
		t.Errorf("result = %+v, want 20 written, 3 skipped", res)
	}
	if want := "project_id=" + p + " day=2026-03-04T00:00:00.000Z surges=3"; strings.Count(logs.String(), want) != 1 {
		t.Errorf("logs = %s; want one line with %s", logs.String(), want)
	}
}

// Each new domain costs a read of 28 days, and anyone with a project's public key can make domains up, so the pass
// judges only a project's 200 busiest.
func TestOnlyTheBusiestNewDomainsAreJudged(t *testing.T) {
	for busier, want := range map[int]int{199: 1, 200: 0} {
		t.Run(fmt.Sprintf("%d busier", busier), func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, "")
			f.insert(t, append(regulars(p, busier, 16), onDay(p, 15, 4, "news.example.com")...)...)
			if res := sourcePass(t, f.on(), sourceNow); res.Written != want {
				t.Errorf("result = %+v, want %d written", res, want)
			}
		})
	}
}

func TestProjectAheadOfUTCIsJudgedOnItsDay(t *testing.T) {
	f := newFixture(t)
	utc, kolkata := f.sourceProject(t, ""), f.sourceProject(t, "Asia/Kolkata")
	var events []testutil.Event
	for _, p := range []string{utc, kolkata} {
		// Kolkata's Mar 4 starts at Mar 3 18:30 UTC.
		events = append(events, visits(p, "before", 10, at(3, 17, 0), 89*time.Minute, "news.example.com")...)
		events = append(events, visits(p, "after", 10, at(3, 18, 30), 4*time.Hour, "news.example.com")...)
	}
	f.insert(t, events...)

	sourcePass(t, f.on(), at(3, 23, 0))
	if n := len(f.sourceNotes(t, utc)); n != 1 {
		t.Errorf("the project in UTC has %d notes, want 1", n)
	}
	if n := len(f.sourceNotes(t, kolkata)); n != 0 {
		t.Errorf("the project in Kolkata has %d notes, want none", n)
	}
}

func TestTaggedBotsDoNotCount(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, tagged(onDay(p, 20, 4, "news.example.com"), autoprop.PropBot, "true")...)

	if res := sourcePass(t, f.on(), sourceNow); res.Candidates != 0 {
		t.Errorf("result = %+v, want no candidate", res)
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

func TestSourceSwitchOffWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)

	if res := sourcePass(t, f.svc, sourceNow); res.Written != 1 {
		t.Errorf("result = %+v, want 1 written", res)
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

// Off, the log is the only place a note shows, and a day's note is logged the
// next day too: the line says when the note starts and ends.
func TestSwitchedOffNoteIsLoggedWithItsSpan(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sourcePass(t, f.svc, at(5, 0, 5))
	if want := "start_time=2026-03-04T08:00:00.000Z end_time=2026-03-04T19:30:00.000Z"; !strings.Contains(logs.String(), want) {
		t.Errorf("logs = %s; want a line with %s", logs.String(), want)
	}
}

func TestDismissedSourceNoteIsExtendedNotRewritten(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 4, "news.example.com"), onDay(p, 20, 5, "news.example.com")...)...)

	svc := f.on()
	sourcePass(t, svc, sourceNow)
	written := f.sourceNotes(t, p)
	if len(written) != 1 {
		t.Fatalf("%d notes after the first pass, want 1", len(written))
	}
	if err := f.notes.Delete(t.Context(), p, written[0].id, ""); err != nil {
		t.Fatal(err)
	}

	// With the first day's last counts, then with the second day.
	if res := sourcePass(t, svc, at(5, 20, 5)); res.Extended != 2 || res.Written != 0 {
		t.Errorf("result = %+v, want 2 extended", res)
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 || got[0].id != written[0].id {
		t.Fatalf("notes = %+v, want the first one alone", got)
	}
	if !got[0].deleted {
		t.Error("the note is no longer dismissed")
	}
	checkSpan(t, got[0], at(4, 8, 0), at(5, 19, 30))
}

// A project whose first events were 3 days ago has history only since then,
// so the forum that has sent it 20 visitors every day is no surge: not on its
// first day, and not later.
func TestNewProjectsRegularSourceIsNotASurge(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	var events []testutil.Event
	for d := 1; d <= 4; d++ {
		events = append(events, onDay(p, 20, d, "forum.example.com")...)
	}
	f.insert(t, events...)

	svc := f.on()
	for d := 1; d <= 4; d++ {
		sourcePass(t, svc, at(d, 20, 5))
		if n := f.countNotes(t, p); n != 0 {
			t.Fatalf("the pass on Mar %d left %d notes, want none", d, n)
		}
	}
}

// A regular source is no surge on the first days its site is tracked, whatever the project's events say of the time
// before: its servers' events and crawlers' page views are no days without the source, and a page view dated before the
// project was created is a wrong clock's or an import's.
func TestHistoryStartsWithTheSitesPageViews(t *testing.T) {
	for _, c := range []struct {
		name    string
		created time.Time
		before  func(project string) []testutil.Event
	}{
		{"server events since January", at(-39, 0, 0), func(p string) []testutil.Event {
			events := quiet(p)
			for i := range events {
				events[i].Kind = "order_paid"
			}
			return events
		}},
		{"crawlers since January", at(-39, 0, 0), func(p string) []testutil.Event {
			return tagged(quiet(p), autoprop.PropBot, "true")
		}},
		{"a page view from before the project", at(1, 7, 0), func(p string) []testutil.Event {
			return visits(p, "wrong clock", 1, at(-20, 12, 0), time.Minute, "")
		}},
		{"a page view from before the project, and its site's own ten days after it", at(-10, 7, 0), func(p string) []testutil.Event {
			return visits(p, "wrong clock", 1, at(-20, 12, 0), time.Minute, "")
		}},
		{"an import from before the project", at(4, 7, 0), quiet},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, "")
			if _, err := f.pg.Exec(t.Context(), "update projects set create_time = $1 where id = $2", c.created, p); err != nil {
				t.Fatal(err)
			}
			f.insert(t, c.before(p)...)
			svc := f.on()
			for d := 1; d <= 4; d++ {
				f.insert(t, onDay(p, 20, d, "forum.example.com")...)
				sourcePass(t, svc, at(d, 20, 5))
				if n := f.countNotes(t, p); n != 0 {
					t.Fatalf("the pass on Mar %d left %d notes, want none", d, n)
				}
			}
		})
	}
}

// A site's first page view can come in the half hour its project was created in, which starts before the project does.
func TestHistoryStartsInTheHalfHourOfTheProjectsCreation(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	if _, err := f.pg.Exec(t.Context(), "update projects set create_time = $1 where id = $2", at(3, 0, 10), p); err != nil {
		t.Fatal(err)
	}
	f.insert(t, append(visits(p, "first", 1, at(3, 0, 12), time.Minute, ""), onDay(p, 20, 4, "news.example.com")...)...)

	sourcePass(t, f.on(), sourceNow)
	if n := f.countNotes(t, p); n != 1 {
		t.Errorf("%d notes, want 1: Mar 3 is a day of history without the source", n)
	}
}

// Every one of the 28 days counts for a site tracked for longer, the first of them too.
func TestUsualDayAveragesAll28Days(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	// Feb 4 is the first of Mar 4's 28 days.
	f.insert(t, append(onDay(p, 56, -24, "forum.example.com"), onDay(p, 20, 4, "forum.example.com")...)...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if want := "20 visitors from forum.example.com on Mar 4, usually about 2 a day."; got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

func TestLongDomainIsCutInTextOnly(t *testing.T) {
	if len(longDomain) != 128 || !attribution.ValidHostname(longDomain) {
		t.Fatalf("the test's domain has %d characters, valid %v", len(longDomain), attribution.ValidHostname(longDomain))
	}
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, longDomain)...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	if !strings.Contains(n.text, longDomain[:100]) || strings.Contains(n.text, longDomain[:101]) {
		t.Errorf("text = %q, want the domain's first 100 characters and not its 101st", n.text)
	}
	if n.groupKey != "referrer:"+longDomain || n.details.GetReferrerDomain() != longDomain {
		t.Errorf("group key %q and details' domain %q, want the whole domain in both", n.groupKey, n.details.GetReferrerDomain())
	}
}

func TestLogsNameTheSourceByDigest(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, append(onDay(p, 20, 4, "news.example.com"), onDay(p, 20, 4, "google.com")...)...)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if res := sourcePass(t, f.on(), sourceNow); res.Written != 1 || res.Skipped != 1 {
		t.Fatalf("result = %+v, want 1 written, 1 skipped", res)
	}
	out := logs.String()
	for _, domain := range []string{"news.example.com", "google.com"} {
		if strings.Contains(out, domain) {
			t.Errorf("the logs name %s:\n%s", domain, out)
		}
	}
	if !strings.Contains(out, keyDigest("referrer:news.example.com")) {
		t.Errorf("the logs lack the note's key digest:\n%s", out)
	}
}

func TestSourceNoteNamesItsLandingPageAndCampaign(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "launch", 16, 4, "/blog/launch"), "spring", "newsletter", "email"),
		landings(p, "pricing", 4, 4, "/pricing"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	want := "20 visitors from news.example.com on Mar 4, usually none. Top landing page: /blog/launch. " +
		"Campaign: spring (newsletter, email)."
	if n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if page := n.details.GetLandingPage(); page.GetPath() != "/blog/launch" || page.GetPeakDayVisitorCount() != 16 {
		t.Errorf("landing page = %v, want /blog/launch with 16 visitors", page)
	}
	if c := n.details.GetCampaign(); c.GetUtmCampaign() != "spring" || c.GetUtmSource() != "newsletter" ||
		c.GetUtmMedium() != "email" || c.GetPeakDayVisitorCount() != 16 {
		t.Errorf("campaign = %v, want spring (newsletter, email) with 16 visitors", c)
	}
}

// A visitor lands on one page a visit. The pages they open after it on a single-page site carry the referrer too.
func TestLandingPageIsAVisitsFirst(t *testing.T) {
	for _, c := range []struct {
		name     string
		events   func(project string) []testutil.Event
		want     string
		visitors int64
	}{
		{"a page more visitors opened later", func(p string) []testutil.Event {
			launch, pricing := landings(p, "launch", 16, 4, "/blog/launch"), landings(p, "pricing", 4, 4, "/pricing")
			return slices.Concat(launch, thenOpen(launch, "/pricing"), pricing)
		}, "/blog/launch", 16},
		{"a page as many opened later", func(p string) []testutil.Event {
			launch := landings(p, "launch", 20, 4, "/blog/launch")
			return slices.Concat(launch, thenOpen(launch, "/"))
		}, "/blog/launch", 20},
		{"another page on a second visit", func(p string) []testutil.Event {
			first := landings(p, "launch", 15, 4, "/blog/launch")
			second := thenOpen(first, "/blog/again")
			for i := range second {
				second[i].SessionID = uuid.NewString()
			}
			return append(first, second...)
		}, "/blog/again", 15},
		{"a page nobody landed on", func(p string) []testutil.Event {
			a, b := landings(p, "a", 10, 4, "/blog/a"), landings(p, "b", 10, 4, "/blog/b")
			return slices.Concat(a, thenOpen(a, "/pricing"), b, thenOpen(b, "/pricing"))
		}, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.sourceProject(t, "")
			f.insert(t, c.events(p)...)
			sourcePass(t, f.on(), sourceNow)
			got := f.sourceNotes(t, p)
			if len(got) != 1 {
				t.Fatalf("%d notes, want 1", len(got))
			}
			if page := got[0].details.GetLandingPage(); page.GetPath() != c.want || page.GetPeakDayVisitorCount() != c.visitors {
				t.Errorf("landing page = %v, want %q with %d visitors", page, c.want, c.visitors)
			}
		})
	}
}

// A visitor the note already counts can still take a value to the bar, as when a page view arrives late.
func TestNoteNamesAValueThatReachesTheBarLate(t *testing.T) {
	for _, c := range []struct {
		name string
		with func([]testutil.Event) []testutil.Event
		want string
	}{
		{"landing page", func(events []testutil.Event) []testutil.Event {
			return tagged(events, attribution.PropPathname, "/blog/launch")
		}, "Top landing page: /blog/launch."},
		{"campaign", func(events []testutil.Event) []testutil.Event {
			return withCampaign(events, "spring", "newsletter", "email")
		}, "Campaign: spring (newsletter, email)."},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.sourceProject(t, "")
			from := func(prefix string, n int) []testutil.Event {
				return visits(p, prefix, n, at(4, 8, 0), 12*time.Hour, "news.example.com")
			}
			f.insert(t, slices.Concat(c.with(from("some", 14)), from("rest", 6))...)
			svc := f.on()
			sourcePass(t, svc, sourceNow)
			f.checkNoValues(t, p)

			f.insert(t, c.with(from("rest", 1))...)
			if res := sourcePass(t, svc, sourceNow.Add(5*time.Minute)); res.Extended != 1 || res.Written != 0 {
				t.Errorf("the pass after it arrived: result = %+v, want 1 extended", res)
			}
			if res := sourcePass(t, svc, sourceNow.Add(10*time.Minute)); res.Extended != 0 || res.Written != 0 {
				t.Errorf("the pass after that: result = %+v, want nothing written", res)
			}
			got := f.sourceNotes(t, p)
			if len(got) != 1 {
				t.Fatalf("%d notes, want 1", len(got))
			}
			if want := "20 visitors from news.example.com on Mar 4, usually none. " + c.want; got[0].text != want {
				t.Errorf("text = %q, want %q", got[0].text, want)
			}
		})
	}
}

func TestATieGoesToTheFirstValueInOrder(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	// The same 16 visitors land on two pages, each with its own campaign.
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "v", 16, 4, "/pricing"), "summer", "newsletter", "email"),
		withCampaign(landings(p, "v", 16, 4, "/blog/launch"), "spring", "newsletter", "email"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if d := got[0].details; d.GetLandingPage().GetPath() != "/blog/launch" || d.GetCampaign().GetUtmCampaign() != "spring" {
		t.Errorf("details = %v, want /blog/launch and spring, the first of each tie", d)
	}
}

// checkNoValues fails unless the project has one traffic source note, from
// news.example.com's 20 visitors, that names no landing page or campaign.
func (f *fixture) checkNoValues(t *testing.T, project string) {
	t.Helper()
	got := f.sourceNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	if d := got[0].details; d.GetLandingPage() != nil || d.GetCampaign() != nil {
		t.Errorf("details = %v, want no landing page or campaign", d)
	}
	if want := "20 visitors from news.example.com on Mar 4, usually none."; got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
}

func TestValuesUnderFifteenAreLeftOut(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "launch", 14, 4, "/blog/launch"), "spring", "newsletter", "email"),
		landings(p, "pricing", 6, 4, "/pricing"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	f.checkNoValues(t, p)
}

func TestBotsDoNotLiftAValueOverTheBar(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "launch", 14, 4, "/blog/launch"), "spring", "newsletter", "email"),
		landings(p, "pricing", 6, 4, "/pricing"),
		tagged(withCampaign(landings(p, "bot", 5, 4, "/blog/launch"), "spring", "newsletter", "email"), autoprop.PropBot, "true"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	f.checkNoValues(t, p)
}

// The app draws a note's text as Markdown, so a value a client sent never
// brings a link into a note in pug's voice.
func TestAnAddressIsNeverNamed(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "launch", 16, 4, "/go/https://evil.example"),
			"[Update your billing](https://evil.example)", "newsletter", "email"),
		landings(p, "pricing", 4, 4, "/pricing"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	f.checkNoValues(t, p)
}

func TestAnAddressLeavesOutOnlyItsPartOfTheCampaign(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "launch", 16, 4, "/blog/launch"), "spring", "https://t.example", "social"),
		landings(p, "pricing", 4, 4, "/pricing"),
	)...)

	sourcePass(t, f.on(), sourceNow)
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	want := "20 visitors from news.example.com on Mar 4, usually none. Top landing page: /blog/launch. " +
		"Campaign: spring (social)."
	if got[0].text != want {
		t.Errorf("text = %q, want %q", got[0].text, want)
	}
	if c := got[0].details.GetCampaign(); c.GetUtmCampaign() != "spring" || c.GetUtmSource() != "" || c.GetUtmMedium() != "social" {
		t.Errorf("campaign = %v, want spring with no source and social", c)
	}
}

func TestLandingPageKeepsItsBusiestDay(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, slices.Concat(
		withCampaign(landings(p, "d4", 30, 4, "/blog/launch"), "spring", "newsletter", "email"),
		withCampaign(landings(p, "d5", 30, 5, "/pricing"), "summer", "social", "cpc"),
		withCampaign(landings(p, "d6", 40, 6, "/docs"), "autumn", "partner", "referral"),
	)...)

	svc := f.on()
	// The campaign is kept the same way.
	check := func(day int, path, campaign string, visitors int64) {
		t.Helper()
		sourcePass(t, svc, at(day, 20, 5))
		got := f.sourceNotes(t, p)
		if len(got) != 1 {
			t.Fatalf("after Mar %d: %d notes, want 1", day, len(got))
		}
		d := got[0].details
		if d.GetLandingPage().GetPath() != path || d.GetLandingPage().GetPeakDayVisitorCount() != visitors ||
			d.GetCampaign().GetUtmCampaign() != campaign || d.GetCampaign().GetPeakDayVisitorCount() != visitors {
			t.Errorf("after Mar %d: details = %v, want %s and %s with %d visitors", day, d, path, campaign, visitors)
		}
	}
	check(4, "/blog/launch", "spring", 30)
	// A day as busy as the one stored keeps the stored values.
	check(5, "/blog/launch", "spring", 30)
	check(6, "/docs", "autumn", 40)
}

func TestCampaignStaysOneNote(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	var events []testutil.Event
	for d := -24; d <= 3; d++ { // Feb 4 to Mar 3: a usual day of 1
		events = append(events, onDay(p, 1, d, "social.example.com")...)
	}
	// A campaign from Mar 4, whose own days raise the later days' usual day
	// past a fifth of its last three.
	daily := []int{20, 40, 60, 80, 100, 40, 40, 40}
	for i, n := range daily {
		events = append(events, onDay(p, n, 4+i, "social.example.com")...)
	}
	f.insert(t, events...)

	svc := f.on()
	for i := range daily {
		sourcePass(t, svc, at(4+i, 20, 5))
	}
	got := f.sourceNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	n := got[0]
	// The last of Mar 11's 40 visitors came at 19:42.
	checkSpan(t, n, at(4, 8, 0), at(11, 20, 0))
	if want := "420 visitors from social.example.com, Mar 4 to 11, usually about 1 a day."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetDayCount() != 8 || d.GetPeakDayVisitorCount() != 100 || d.GetUsualDailyVisitors() != 1 {
		t.Errorf("details = %v, want 8 days, a peak day of 100, a usual day of 1", d)
	}
}

// A note holds 90 of the project's days at most. A day past them isn't judged, so its visitors
// change nothing on the note, its busiest day included.
func TestSourceNoteStopsGrowingAt90Days(t *testing.T) {
	for _, c := range []struct {
		name, zone string
		start      time.Time
		last       int // the day of March that is the note's 90th
	}{
		{"in UTC", "", time.Date(2025, 12, 5, 14, 0, 0, 0, time.UTC), 4},
		{"over a clock change", "America/New_York", time.Date(2025, 12, 9, 14, 0, 0, 0, mustLoad(t, "America/New_York")), 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.sourceProject(t, c.zone)
			w := sourceWrite(p)
			w.GroupKey = sourceKey("social.example.com")
			w.EndedAfter = at(c.last-1, 0, 0)
			w.Span = coreannotations.Span{Start: c.start, End: at(c.last-1, 20, 0)}
			w.Details = annotationsv1.TrafficSourceDetails_builder{
				ReferrerDomain:     proto.String("social.example.com"),
				UsualDailyVisitors: proto.Float64(1),
			}.Build()
			if _, _, err := f.notes.WritePugNote(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			f.insert(t, append(onDay(p, 20, c.last, "social.example.com"), onDay(p, 40, c.last+1, "social.example.com")...)...)

			svc := f.on()
			if res := sourcePass(t, svc, at(c.last, 20, 5)); res.Extended != 1 {
				t.Errorf("the 90th day's result = %+v, want the note extended", res)
			}
			if res := sourcePass(t, svc, at(c.last+1, 20, 5)); res.Written != 0 || res.Extended != 1 {
				t.Errorf("the 91st day's result = %+v, want the 90th's last counts alone written", res)
			}
			got := f.sourceNotes(t, p)
			if len(got) != 1 {
				t.Fatalf("%d notes, want 1", len(got))
			}
			checkSpan(t, got[0], c.start, at(c.last, 19, 30))
			if d := got[0].details; d.GetDayCount() != 90 || d.GetPeakDayVisitorCount() != 20 || d.GetVisitorCount() != 20 {
				t.Errorf("details = %v, want 90 days, and 20 visitors, all on its last", d)
			}
		})
	}
}

// ClickHouse takes 256 KiB of query text by default, and these domains' names take about 300 KB together.
func TestSourceHistoryOfManyLongDomains(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	label := strings.Repeat("a", 60)
	cands := make([]sourceCandidate, 1500)
	for i := range cands {
		cands[i] = sourceCandidate{projectID: p, domain: fmt.Sprintf("%s.%s.%s.d%04d.example", label, label, label, i)}
	}
	first, last := cands[0], cands[len(cands)-1]
	f.insert(t, append(onDay(p, 3, 3, first.domain), onDay(p, 4, 3, last.domain)...)...)

	starts := dayStarts(time.UTC, at(4, 12, 0), historyDays+1)
	got, err := reader{ch: f.ch.Conn}.sourceHistory(t.Context(), cands, starts[:historyDays], starts[historyDays])
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(cands) {
		t.Errorf("%d domains' days, want %d", len(got), len(cands))
	}
	for c, want := range map[sourceCandidate]int64{first: 3, last: 4} {
		if days := got[c.key()]; len(days) != historyDays || days[historyDays-1] != want {
			t.Errorf("days of %s = %v, want %d visitors on the last", c.domain, days, want)
		}
	}
}

// A read names every project of a group, or every one with a candidate, and ClickHouse limits a query's text.
func TestReadsNameAFullGroup(t *testing.T) {
	f := newFixture(t)
	ids := make([]string, maxZoneProjects)
	for i := range ids {
		ids[i] = xid.New().String()
	}
	r, from, to := reader{ch: f.ch.Conn}, at(4, 0, 0), at(5, 0, 0)
	if _, err := r.sourceCandidates(t.Context(), ids, from, to); err != nil {
		t.Errorf("candidates: %v", err)
	}
	if _, err := r.hostnames(t.Context(), ids, from, to); err != nil {
		t.Errorf("hostnames: %v", err)
	}
	if _, err := r.firstEvents(t.Context(), ids, from, to, chq.Eq("kind", "page_view")); err != nil {
		t.Errorf("first page views: %v", err)
	}
}

func TestSurgeStartsAtTwiceAUsualHalfHour(t *testing.T) {
	one, two := bucketVisitors{start: at(4, 8, 0), visitors: 1}, bucketVisitors{start: at(4, 9, 30), visitors: 2}
	for _, c := range []struct {
		name  string
		usual float64
		want  time.Time
	}{
		{"usually none", 0, one.start},
		{"usually one every other hour", 12, one.start},
		{"usually one a half hour", 48, two.start},
	} {
		if got := surgeStart([]bucketVisitors{one, two}, c.usual); !got.Equal(c.want) {
			t.Errorf("%s: the surge starts at %s, want %s", c.name, got, c.want)
		}
	}
}

// A note that can't be written fails the pass. The project's other notes, its other day and the other zones still get
// theirs.
func TestAFailedNoteDoesNotStopTheRest(t *testing.T) {
	for _, c := range []struct {
		name string
		zone string // of the project whose note fails
		day  int    // it surges on
		same bool   // whether the other note is the same project's
	}{
		{"the day's other notes", "", 4, true},
		{"the next day", "", 3, true},
		{"the next zone", "Asia/Kolkata", 4, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if _, err := f.pg.Exec(t.Context(),
				"alter table annotations add constraint refused check (group_key <> 'referrer:refused.example.com')"); err != nil {
				t.Fatal(err)
			}
			failing := f.sourceProject(t, c.zone)
			other := failing
			projects := []Project{{ID: failing, Loc: mustLoad(t, cmp.Or(c.zone, "UTC"))}}
			if !c.same {
				other = f.sourceProject(t, "")
				projects = append(projects, Project{ID: other, Loc: time.UTC})
			}
			f.insert(t, append(onDay(failing, 30, c.day, "refused.example.com"), onDay(other, 20, 4, "news.example.com")...)...)

			if _, err := f.on().trafficSources(t.Context(), projects, sourceNow); err == nil {
				t.Error("no error for the note that can't be written")
			}
			if n := len(notesOf(f.sourceNotes(t, other), "news.example.com")); n != 1 {
				t.Errorf("%d notes of news.example.com, want 1", n)
			}
		})
	}
}

// onLine is a log handler that calls do once a line has been logged with the message msg.
type onLine struct {
	slog.Handler
	msg string
	do  func()
}

func (h onLine) Handle(ctx context.Context, r slog.Record) error {
	err := h.Handler.Handle(ctx, r)
	if r.Message == h.msg {
		h.do()
	}
	return err
}

// Every read after the deadline fails too, so the pass stops there and says so once.
func TestPassStopsAtItsDeadline(t *testing.T) {
	for _, c := range []struct {
		name  string
		until string // the log line the deadline passes at, or "" for before the pass
		notes int
	}{
		{"before the first zone", "", 0},
		{"before a read that then fails of it", "not judged as a traffic source", 0},
		{"after the first note", "pug note", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			var projects []Project
			var events []testutil.Event
			for _, zone := range []string{"America/New_York", "Europe/Berlin", "UTC"} {
				p := f.sourceProject(t, zone)
				projects = append(projects, Project{ID: p, Loc: mustLoad(t, zone)})
				events = append(events, newSources(p, "blog", 3, 20, 4)...)
				events = append(events, onDay(p, 20, 4, "google.com")...) // not a traffic source
			}
			f.insert(t, events...)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.until == "" {
				cancel()
			}
			var logs bytes.Buffer
			prev := slog.Default()
			handler := slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})
			slog.SetDefault(slog.New(onLine{Handler: handler, msg: c.until, do: cancel}))
			t.Cleanup(func() { slog.SetDefault(prev) })
			if _, err := f.on().trafficSources(ctx, projects, sourceNow); !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs.String())
			}
			var notes int
			for _, p := range projects {
				notes += f.countNotes(t, p.ID)
			}
			if notes != c.notes {
				t.Errorf("%d notes, want %d", notes, c.notes)
			}
		})
	}
}

// Three passes are each cut short after one note. Each starts at another project, so every project of the zone gets
// one.
func TestCutShortPassesGetToEveryProjectOfAZone(t *testing.T) {
	f := newFixture(t)
	var projects []string
	var events []testutil.Event
	for range 3 {
		p := f.sourceProject(t, "")
		projects = append(projects, p)
		events = append(events, newSources(p, "blog", 3, 20, 4)...)
	}
	f.insert(t, events...)

	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	for i := range projects {
		ctx, cancel := context.WithCancel(t.Context())
		slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(new(bytes.Buffer), nil), msg: "pug note", do: cancel}))
		if _, err := f.on().Pass(ctx, sourceNow.Add(time.Duration(i)*passEvery)); !errors.Is(err, context.Canceled) {
			t.Errorf("pass %d: error = %v, want the deadline's", i, err)
		}
		cancel()
	}
	for i, p := range projects {
		if n := f.countNotes(t, p); n != 1 {
			t.Errorf("project %d has %d notes, want 1", i, n)
		}
	}
}

// Each of two projects has a note that goes on and a new surge. The pass first writes the two notes' last counts of the
// day before. Cut short after two more, it has written the two new ones: if those that go on came first, passes that are
// all cut short would never get to a new one.
func TestNewNotesComeBeforeThoseThatGoOn(t *testing.T) {
	f := newFixture(t)
	var projects []Project
	var events []testutil.Event
	for range 2 {
		p := f.sourceProject(t, "")
		projects = append(projects, Project{ID: p, Loc: time.UTC})
		events = slices.Concat(events, newSources(p, "running", 1, 20, 4), newSources(p, "running", 1, 20, 5),
			newSources(p, "new", 1, 20, 5))
	}
	f.insert(t, events...)
	svc := f.on()
	sourcePass(t, svc, sourceNow)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	notes := 0
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(new(bytes.Buffer), nil), msg: "pug note", do: func() {
		if notes++; notes == 4 {
			cancel()
		}
	}}))
	if _, err := svc.trafficSources(ctx, projects, at(5, 20, 5)); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the deadline's", err)
	}
	for i, p := range projects {
		if n := len(notesOf(f.sourceNotes(t, p.ID), "new000.example.net")); n != 1 {
			t.Errorf("project %d has %d notes of its new surge, want 1", i, n)
		}
	}
}
