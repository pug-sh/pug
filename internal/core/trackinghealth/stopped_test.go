package trackinghealth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/go-cmp/cmp"

	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const stoppedEvents = healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_STOPPED_EVENTS

// dayNumber is the day that starts at t, midnight UTC, as sentDay counts days.
func dayNumber(t time.Time) int32 { return int32(t.Unix() / (24 * 60 * 60)) }

// sentBy is an event that counts[i] visitors sent on each day in turn, from 9:00
// to 18:00 UTC. The last of its days is March 13, a Friday, and the first is no
// more than four weeks before.
func sentBy(counts ...int64) sentKind {
	var k sentKind
	for i, n := range counts {
		if n == 0 {
			continue
		}
		day := on(13-(len(counts)-1-i), 0)
		k.days = append(k.days, sentDay{day: dayNumber(day), visitors: n, first: day.Add(9 * time.Hour), last: day.Add(18 * time.Hour)})
	}
	return k
}

// weeks is four weeks of counts, each week's from Saturday to Friday.
func weeks(week ...int64) []int64 { return slices.Repeat(week, 4) }

func TestOverdue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts []int64
		// after is the silence from which the event is overdue.
		after time.Duration
	}{
		{"8 a day", weeks(8, 8, 8, 8, 8, 8, 8), 2 * day24},
		{"3 a day", weeks(3, 3, 3, 3, 3, 3, 3), 5 * day24},
		{"1 a day", weeks(1, 1, 1, 1, 1, 1, 1), 15 * day24},
		// Silent from Friday 18:00 to Monday 9:00, each week.
		{"8 a day, but not at the weekend", weeks(0, 0, 8, 8, 8, 8, 8), 2 * 63 * time.Hour},
		// The launch counts for 2, twice the median, so 29 in four weeks are usual.
		{"1 a day, then a launch", append(slices.Repeat([]int64{1}, 27), 40), 15 * 28 * day24 / 29},
		{"10 a day, fading to 1", append(slices.Repeat([]int64{10}, 21), 1, 1, 1, 1, 1, 1, 1), 15 * day24},
		// The 26 days and the morning before it came back are a silence too.
		{"back for 2 busy days", append(make([]int64, 26), 100, 100), 2 * (26*day24 + 9*time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, last := sentBy(tc.counts...), on(13, 18)
			if k.overdue(last.Add(tc.after-time.Minute), time.UTC) {
				t.Errorf("overdue a minute before %v of silence", tc.after)
			}
			if !k.overdue(last.Add(tc.after+time.Minute), time.UTC) {
				t.Errorf("not overdue after %v of silence", tc.after)
			}
		})
	}
}

func TestDueAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts []int64
		want   time.Duration
	}{
		{"8 a day", weeks(8, 8, 8, 8, 8, 8, 8), 3 * time.Hour},
		{"100 a day, as long as pug takes to see a version", weeks(100, 100, 100, 100, 100, 100, 100), 30 * time.Minute},
		{"1 a day", weeks(1, 1, 1, 1, 1, 1, 1), day24},
		{"1 a week, a day at most", weeks(0, 0, 0, 0, 0, 0, 1), day24},
	} {
		if got := sentBy(tc.counts...).dueAgain().Sub(on(13, 18)); got != tc.want {
			t.Errorf("%s: due again after %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOverdueCountsFromTheProjectsMidnight(t *testing.T) {
	k, last, kolkata := sentBy(append(make([]int64, 26), 100, 100)...), on(13, 18), zone(t, "Asia/Kolkata")
	// Midnight in Kolkata is 5.5 hours before UTC's.
	after := 2 * (26*day24 + 14*time.Hour + 30*time.Minute)
	if k.overdue(last.Add(after-time.Minute), kolkata) || !k.overdue(last.Add(after+time.Minute), kolkata) {
		t.Errorf("want it overdue from %v of silence on", after)
	}
}

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load the zone: %v", err)
	}
	return loc
}

func TestVisitedSince(t *testing.T) {
	tenADay := weeks(10, 10, 10, 10, 10, 10, 10)
	weekdays := weeks(0, 0, 10, 10, 10, 10, 10)
	hundredADay := weeks(100, 100, 100, 100, 100, 100, 100)
	kolkata, london := zone(t, "Asia/Kolkata"), zone(t, "Europe/London")
	for _, tc := range []struct {
		name string
		// before is the project's visitors on each of the four weeks' days, and
		// since on each day from March 14 on.
		before, since []int64
		now           time.Time
		loc           *time.Location
		want          bool
	}{
		{"as many as before", tenADay, []int64{10, 10, 10}, on(17, 0), time.UTC, true},
		{"half as many", tenADay, []int64{5, 5, 5}, on(17, 0), time.UTC, true},
		{"under half", tenADay, []int64{5, 5, 4}, on(17, 0), time.UTC, false},
		{"nobody", tenADay, nil, on(17, 0), time.UTC, false},
		{"an hour into a day", tenADay, []int64{6, 6}, on(16, 1), time.UTC, true},
		{"only on a day that starts now", tenADay, []int64{0, 0, 11}, on(16, 0), time.UTC, false},
		{"the same, a minute into that day", tenADay, []int64{0, 0, 11}, on(16, 0).Add(time.Minute), time.UTC, true},
		{"a day that began earlier in the project's zone", tenADay, []int64{6}, on(15, 0), kolkata, false},
		{"the same day in UTC", tenADay, []int64{6}, on(15, 0), time.UTC, true},
		{"weekdays only, on Sunday evening", weekdays, []int64{0, 0}, on(15, 18), time.UTC, false},
		{"weekdays only, on Tuesday evening", weekdays, []int64{0, 0, 10, 10}, on(17, 18), time.UTC, true},
		// In London, March 29 has 23 hours.
		{"under half of 16 days, one of them short", hundredADay, append(slices.Repeat([]int64{50}, 15), 49), on(29, 23), london, false},
		{"under half of 15 days and 11 of 23 hours", hundredADay, append(slices.Repeat([]int64{50}, 15), 23), on(29, 11), london, false},
		{"half of them", hundredADay, append(slices.Repeat([]int64{50}, 15), 24), on(29, 11), london, true},
		// Most days had nobody, so the median day is 0.
		{"few before and nobody since", weeks(0, 0, 0, 0, 0, 0, 3), nil, on(17, 0), time.UTC, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visitors := map[int32]int64{}
			for i, n := range slices.Concat(tc.before, tc.since) {
				if n > 0 {
					visitors[dayNumber(on(13-27+i, 0))] = n
				}
			}
			if got := sentBy(1).visitedSince(visitors, tc.now, tc.loc); got != tc.want {
				t.Errorf("visitedSince = %t, want %t", got, tc.want)
			}
		})
	}
}

// daysOf is an event's days under two names: each like before in the four weeks up to
// March 13, unlike any other in the week before, and then those since.
func daysOf(before twoNames, since ...twoNames) map[int32]twoNames {
	weekBefore := slices.Repeat([]twoNames{{either: 90, old: 90, own: 90, visitors: 500, others: 500}}, 7)
	out := map[int32]twoNames{}
	for i, d := range slices.Concat(weekBefore, slices.Repeat([]twoNames{before}, fourWeeks), since) {
		out[dayNumber(on(13-34+i, 0))] = d
	}
	return out
}

func TestTakenOver(t *testing.T) {
	days := func(n int, d twoNames) []twoNames { return slices.Repeat([]twoNames{d}, n) }
	// Sent by one in ten visitors, and by none of them under pug's own name.
	old, none, back := twoNames{10, 10, 0, 100, 60}, twoNames{0, 0, 0, 100, 60}, twoNames{10, 0, 10, 100, 60}
	for _, tc := range []struct {
		name   string
		before twoNames
		since  []twoNames
		want   bool
	}{
		{"as often as before", old, days(3, back), true},
		{"three quarters as often", old, []twoNames{{8, 0, 8, 100, 60}, {7, 0, 7, 100, 60}, {8, 0, 8, 100, 60}}, true},
		{"less", old, []twoNames{{8, 0, 8, 100, 60}, {7, 0, 7, 100, 60}, {7, 0, 7, 100, 60}}, false},
		{"never", old, days(3, none), false},
		{"half as often, by half the visitors", old, days(3, twoNames{5, 0, 5, 50, 30}), true},
		{"as often as before, by three times the visitors", old, days(3, twoNames{10, 0, 10, 300, 180}), false},
		{"back after 5 days", old, append(days(5, none), back, back), true},
		{"back this evening", old, append(days(5, none), twoNames{3, 0, 3, 100, 60}), false},
		{"stopped again", old, append(days(2, back), none, none, none), false},
		// Those who click make no more visitors.
		{"replaced by autocapture, so that everyone sends clicks too", twoNames{10, 10, 0, 100, 5}, days(3, twoNames{10, 0, 10, 100, 95}), true},

		// A server's 20 and a browser's 20, for a visitor id each.
		{"the server's stops, and its ids go", twoNames{40, 20, 20, 40, 20}, days(3, twoNames{20, 0, 20, 20, 20}), false},
		{"and nobody sends anything else", twoNames{40, 20, 20, 40, 0}, days(3, twoNames{20, 0, 20, 20, 0}), false},
		{"the server sends pug's name too", twoNames{40, 20, 20, 40, 20}, days(3, twoNames{40, 0, 40, 40, 20}), true},
		{"and half the visitors come", twoNames{40, 20, 20, 40, 20}, days(3, twoNames{20, 0, 20, 20, 10}), true},
		{"the server's stops while three times as many visitors come", twoNames{40, 20, 20, 100, 60}, days(3, twoNames{40, 0, 40, 300, 180}), false},
		{"renamed page by page, the last ones by autocapture", twoNames{40, 20, 20, 100, 5}, days(3, twoNames{40, 0, 40, 100, 95}), true},

		// A server's 10 and a browser's 40, which alone come often enough for three quarters of both.
		{"the server's few stop, and their ids go", twoNames{50, 10, 40, 50, 40}, days(3, twoNames{40, 0, 40, 40, 40}), false},
		{"few, and nobody sends anything else", twoNames{50, 10, 40, 50, 0}, days(3, twoNames{40, 0, 40, 40, 0}), false},
		{"half of the ten come under pug's name", twoNames{50, 10, 40, 50, 40}, days(3, twoNames{45, 0, 45, 45, 40}), true},
		{"four of them", twoNames{50, 10, 40, 50, 40}, days(3, twoNames{44, 0, 44, 44, 40}), false},

		// On a weekend, when four in ten come and nobody sends anything else.
		{"renamed a week before the old name was last seen", twoNames{40, 30, 10, 40, 0}, days(2, twoNames{16, 0, 16, 16, 0}), true},
		{"both names from the same page, until one was dropped", twoNames{40, 40, 40, 40, 0}, days(2, twoNames{16, 0, 16, 16, 0}), true},
		{"and pug's was missing for one visitor in ten", twoNames{40, 40, 36, 40, 0}, days(2, twoNames{14, 0, 14, 14, 0}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sentBy(1).takenOver(daysOf(tc.before, tc.since...), on(14+len(tc.since), 0), time.UTC); got != tc.want {
				t.Errorf("takenOver = %t, want %t", got, tc.want)
			}
		})
	}
}

// Whatever part of the two came under pug's own name, that name has taken over once it comes three quarters as often as
// both did and at least half of what came under the other goes on, and not with one less.
func TestTakenOverAtAnyShare(t *testing.T) {
	for own := int64(10); own < 1000; own += 10 {
		// A thousand a day under the two, for a visitor id each, and a thousand other visitors.
		old := 1000 - own
		before := twoNames{1000, old, own, 2000, 1000}
		enough := max(750-own, old/2)
		goesOn := map[int64]bool{0: false, enough - 1: false, enough: true, old: true}
		if own <= 250 {
			// No break can pass for a rename then, and fewer visitors count in full.
			goesOn = map[int64]bool{0: false, old: true}
		}
		for n, want := range goesOn {
			since := twoNames{own + n, 0, own + n, 1000 + own + n, 1000}
			if got := sentBy(1).takenOver(daysOf(before, since, since), on(16, 0), time.UTC); got != want {
				t.Errorf("%d in 1000 under pug's name, and %d of the others go on: takenOver = %t, want %t", own, n, got, want)
			}
		}
	}
}

// It goes by what had come by then, and today counts as much as has passed of it.
func TestTakenOverByThen(t *testing.T) {
	silent := twoNames{0, 0, 0, 40, 0}
	days := daysOf(twoNames{40, 20, 20, 40, 0}, twoNames{40, 0, 40, 40, 0}, twoNames{14, 0, 14, 14, 0}, silent, silent, silent, silent)
	for now, want := range map[time.Time]bool{on(14, 0): false, on(15, 12): true, on(20, 0): false} {
		if got := sentBy(1).takenOver(days, now, time.UTC); got != want {
			t.Errorf("takenOver by %v = %t, want %t", now, got, want)
		}
	}
}

// listed is one event of a check's answer.
type listed struct {
	kind     string
	visitors int64
	last     time.Time
	auto     bool
}

// stoppedIn returns the events c lists.
func stoppedIn(c *healthv1.TrackingCheck) []listed {
	var out []listed
	for _, e := range c.GetStoppedEvents().GetEvents() {
		out = append(out, listed{e.GetEventKind(), e.GetVisitorCount(), e.GetLastEventTime().AsTime(), e.GetAutoCaptured()})
	}
	return out
}

func TestStoppedEventsCheck(t *testing.T) {
	stopped := func(kind string, visitors int64, web bool) sentKind {
		k := sentBy(1)
		k.kind, k.visitors, k.web = kind, visitors, web
		return k
	}
	for _, tc := range []struct {
		name    string
		stopped []sentKind
		judged  int
		want    healthv1.TrackingCheckState
		events  []listed
	}{
		{"none could be judged", nil, 0, ok, nil},
		{"none stopped", nil, 3, ok, nil},
		{"some stopped", []sentKind{
			stopped("form_submit", 20, true),
			stopped("signup", 60, true),
			stopped("scroll", 500, true),
			stopped("form_start", 60, false),
		}, 6, info, []listed{
			{"scroll", 500, on(13, 18), true},
			// From an app, so its browser SDK isn't what sent it.
			{"form_start", 60, on(13, 18), false},
			{"signup", 60, on(13, 18), false},
			{"form_submit", 20, on(13, 18), true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := stoppedEventsCheck(tc.stopped, tc.judged)
			if c.GetState() != tc.want || !slices.Equal(stoppedIn(c), tc.events) {
				t.Errorf("state = %v, events = %v, want %v, %v", c.GetState(), stoppedIn(c), tc.want, tc.events)
			}
			d := c.GetStoppedEvents()
			if d.GetStoppedEventKindCount() != int64(len(tc.stopped)) || d.GetJudgedEventKindCount() != int64(tc.judged) {
				t.Errorf("stopped = %d, judged = %d, want %d, %d", d.GetStoppedEventKindCount(), d.GetJudgedEventKindCount(), len(tc.stopped), tc.judged)
			}
			if c.HasEventCount() || c.HasOldestEventTime() || c.HasNewestEventTime() {
				t.Errorf("check = %v, want no count or times of its own", c)
			}
		})
	}

	// As when a release renames them all.
	var renamed []sentKind
	for i := range 40 {
		renamed = append(renamed, stopped(fmt.Sprintf("old_name_%02d", i), int64(20+i), false))
	}
	c := stoppedEventsCheck(renamed, 40)
	events := stoppedIn(c)
	if len(events) != 20 || events[0].kind != "old_name_39" || events[19].kind != "old_name_20" {
		t.Errorf("events = %v, want the 20 that the most visitors sent", events)
	}
	if got := c.GetStoppedEvents().GetStoppedEventKindCount(); got != 40 {
		t.Errorf("stopped = %d, want all 40", got)
	}
}

// daily is an event that n visitors, the next ones out of a pool each day, sent
// every day from first to last days ago, an hour before the time of now.
type daily struct {
	kind        string
	n, pool     int
	first, last int
	who         string
	auto        map[string]string
}

func (d daily) events(project string, now time.Time) []testutil.Event {
	var out []testutil.Event
	for ago := d.first; ago >= d.last; ago-- {
		for i := range d.n {
			out = append(out, testutil.Event{
				ProjectID:  project,
				Kind:       d.kind,
				DistinctID: fmt.Sprintf("%s%d", d.who, ((d.first-ago)*d.n+i)%d.pool),
				Auto:       maps.Clone(d.auto),
				OccurTime:  now.Add(-time.Hour - time.Duration(ago)*day24),
			})
		}
	}
	return out
}

func TestStoppedEventsFindsWhatStopped(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	web := map[string]string{"$platform": "web"}
	f.insert(slices.Concat(
		daily{kind: "page_view", n: 8, pool: 20, first: 60, auto: web}.events("", now),
		daily{kind: "signup", n: 3, pool: 20, first: 60, auto: web}.events("", now),
		daily{kind: "scroll", n: 4, pool: 18, first: 60, last: 10, auto: web}.events("", now),
		// Fewer rage clicks are no problem.
		daily{kind: "rage_click", n: 4, pool: 20, first: 60, last: 10, auto: web}.events("", now),
		// Neither a bot nor another project keeps an event going.
		daily{kind: "scroll", n: 4, pool: 20, first: 60, auto: map[string]string{"$platform": "web", "$bot": "true"}}.events("", now),
		daily{kind: "scroll", n: 4, pool: 20, first: 60, auto: web}.events("p_other", now),
	)...)
	c := f.check(Project{}, now, stoppedEvents)
	want := []listed{{"scroll", 18, now.Add(-time.Hour - 10*day24), true}}
	if got := stoppedIn(c); c.GetState() != info || !slices.Equal(got, want) {
		t.Errorf("state = %v, events = %v, want INFO, %v", c.GetState(), got, want)
	}
	if got := c.GetStoppedEvents().GetJudgedEventKindCount(); got != 3 {
		t.Errorf("judged = %d, want page_view, signup and scroll", got)
	}
}

func TestStoppedEventsJudges(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	visits := daily{kind: "page_view", n: 8, pool: 20, first: 117}
	stopped := daily{kind: "a", n: 4, pool: 20, first: 60, last: 10}
	// Sent every 10 days, by 5 others each time. The check reads 118 days, so 20
	// days lie between the first and the last it sees.
	rare := []daily{visits}
	for _, ago := range []int{109, 99, 89} {
		rare = append(rare, daily{kind: "a", n: 5, pool: 5, first: ago, last: ago, who: fmt.Sprintf("%d days ago ", ago)})
	}
	rareAnd := func(ago int, auto map[string]string) []daily {
		return append(slices.Clone(rare), daily{kind: "a", n: 1, pool: 1, first: ago, last: ago, auto: auto})
	}
	for i, tc := range []struct {
		name   string
		sent   []daily
		judged int64
		listed bool
	}{
		{"one that stopped", []daily{visits, stopped}, 2, true},
		{"one that came back", []daily{visits, stopped, {kind: "a", n: 1, pool: 1}}, 2, false},
		{"silent for 3 days, when 15 visitors take almost 4", []daily{visits, {kind: "a", n: 4, pool: 20, first: 60, last: 3}}, 2, false},
		{"one that stopped with the visits", []daily{stopped, {kind: "page_view", n: 8, pool: 20, first: 117, last: 10}}, 2, false},
		{"last seen 89 days ago", []daily{visits, {kind: "a", n: 4, pool: 20, first: 117, last: 89}}, 2, true},
		{"last seen 90 days ago", []daily{visits, {kind: "a", n: 4, pool: 20, first: 117, last: 90}}, 1, false},
		{"four weeks of history", []daily{visits, {kind: "a", n: 4, pool: 20, first: 37, last: 10}}, 2, true},
		{"a day less", []daily{visits, {kind: "a", n: 4, pool: 20, first: 36, last: 10}}, 1, false},
		{"15 visitors", []daily{visits, {kind: "a", n: 1, pool: 15, first: 60, last: 20}}, 2, true},
		{"14 visitors", []daily{visits, {kind: "a", n: 1, pool: 14, first: 60, last: 20}}, 1, false},
		{"14 visitors, and one the day before the four weeks", []daily{
			visits, {kind: "a", n: 1, pool: 14, first: 60, last: 20}, {kind: "a", n: 1, pool: 1, first: 48, last: 48, who: "early"},
		}, 1, false},
		{"a rare one, seen before the events it reads", rareAnd(119, nil), 2, true},
		{"a rare one, seen an hour before them", rareAnd(118, nil), 2, true},
		{"a rare one, sent before them by a bot", rareAnd(119, map[string]string{"$bot": "true"}), 1, false},
		{"a rare one, dated before the project was created", rareAnd(1001, nil), 1, false},
		{"a rare one, not seen before", rare, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("p_%d", i)
			for _, d := range tc.sent {
				f.insert(d.events(project, now)...)
			}
			c := f.check(Project{ID: project}, now, stoppedEvents)
			if got := stoppedIn(c); (len(got) == 1 && got[0].kind == "a") != tc.listed || len(got) > 1 {
				t.Errorf("events = %v, want the stopped one listed: %t", got, tc.listed)
			}
			if got := c.GetStoppedEvents().GetJudgedEventKindCount(); got != tc.judged {
				t.Errorf("judged = %d, want %d", got, tc.judged)
			}
		})
	}
}

// An event that goes on under pug's own name for it didn't stop.
func TestStoppedEventsLeavesOutWhatPugsNameTookOver(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	visits := daily{kind: "page_view", n: 8, pool: 20, first: 60}
	old := daily{kind: "sign_up", n: 4, pool: 20, first: 60, last: 10}
	bot := daily{kind: "signup", n: 4, pool: 20, first: 9, auto: map[string]string{"$bot": "true"}}
	for i, tc := range []struct {
		name   string
		sent   []daily
		listed []string
	}{
		{"renamed", []daily{old, {kind: "signup", n: 4, pool: 20, first: 9}}, nil},
		{"sent under both names, by the same visitors", []daily{old, {kind: "signup", n: 4, pool: 20, first: 60}}, nil},
		{"back under pug's name a week later", []daily{old, {kind: "signup", n: 4, pool: 20, first: 3}}, nil},
		{"another tool's name, replaced", []daily{
			{kind: "order_completed", n: 4, pool: 20, first: 60, last: 10}, {kind: "purchase", n: 4, pool: 20, first: 9},
		}, nil},
		{"an app's old versions, after most people had the new one", []daily{
			{kind: "sign_up", n: 1, pool: 20, first: 47, last: 20},
			{kind: "signup", n: 3, pool: 20, first: 47, last: 20, who: "updated "}, {kind: "signup", n: 4, pool: 20, first: 19},
		}, nil},
		// Two visitor ids for one order, so nothing says that they are one.
		{"a server's, while the browser's goes on", []daily{
			{kind: "order_completed", n: 4, pool: 20, first: 60, last: 10, who: "customer "}, {kind: "purchase", n: 4, pool: 20, first: 60},
		}, []string{"order_completed"}},
		// The server's ids go when its event does, and half of the project's visitors with them.
		{"a server's, for as many visitor ids as the browser's", []daily{
			{kind: "order_completed", n: 8, pool: 20, first: 60, last: 10, who: "customer "}, {kind: "purchase", n: 8, pool: 20, first: 60},
		}, []string{"order_completed"}},
		{"a server's, renamed", []daily{
			{kind: "order_completed", n: 8, pool: 20, first: 60, last: 10, who: "customer "},
			{kind: "purchase", n: 8, pool: 20, first: 9, who: "customer "},
		}, nil},
		// Four in five come under pug's name already.
		{"a server's few, while the browser's many go on", []daily{
			{kind: "order_completed", n: 2, pool: 20, first: 60, last: 10, who: "customer "}, {kind: "purchase", n: 8, pool: 20, first: 60},
		}, []string{"order_completed"}},
		{"a server's few, renamed", []daily{
			{kind: "order_completed", n: 2, pool: 20, first: 60, last: 10, who: "customer "}, {kind: "purchase", n: 8, pool: 20, first: 60},
			{kind: "purchase", n: 2, pool: 20, first: 9, who: "customer "},
		}, nil},
		{"not sent under pug's name", []daily{old}, []string{"sign_up"}},
		{"sent under it by a bot alone", []daily{old, bot}, []string{"sign_up"}},
		{"pug's own name, replaced by another", []daily{
			{kind: "signup", n: 4, pool: 20, first: 60, last: 10}, {kind: "sign_up", n: 4, pool: 20, first: 9},
		}, []string{"signup"}},
		{"beside one of the site's own, renamed too", []daily{
			old, {kind: "signup", n: 4, pool: 20, first: 9},
			{kind: "tour_booked", n: 4, pool: 20, first: 60, last: 10}, {kind: "booked_tour", n: 4, pool: 20, first: 9},
		}, []string{"tour_booked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("p_%d", i)
			var events []testutil.Event
			for _, d := range append(tc.sent, visits) {
				events = append(events, d.events(project, now)...)
			}
			f.insert(events...)
			var got []string
			for _, e := range stoppedIn(f.check(Project{ID: project}, now, stoppedEvents)) {
				got = append(got, e.kind)
			}
			if !slices.Equal(got, tc.listed) {
				t.Errorf("events = %v, want %v", got, tc.listed)
			}
		})
	}
}

// The read holds everyone's four weeks, whichever of them was last seen first.
func TestActionsByDay(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	f.insert(slices.Concat(
		daily{kind: "order_completed", n: 4, pool: 20, first: 80, last: 45, who: "customer "}.events("", now),
		daily{kind: "purchase", n: 3, pool: 20, first: 80}.events("", now),
		daily{kind: "sign_up", n: 4, pool: 20, first: 80, last: 10}.events("", now),
		daily{kind: "signup", n: 2, pool: 20, first: 9}.events("", now),
	)...)
	lastSeen := func(kind string, ago int32) sentKind {
		return sentKind{kind: kind, days: []sentDay{{day: dayNumber(now) - ago}}}
	}
	broke, renamed := lastSeen("order_completed", 45), lastSeen("sign_up", 10)
	r := reader{ch: f.ch.Conn, project: Project{ID: projectID}, to: now}
	for _, kinds := range [][]sentKind{{broke, renamed}, {renamed, broke}} {
		got, err := r.actionsByDay(t.Context(), kinds, time.UTC)
		if err != nil {
			t.Fatalf("actionsByDay: %v", err)
		}
		for _, tc := range []struct {
			kind string
			ago  int32
			want twoNames
		}{
			{"order_completed", 73, twoNames{}},
			{"order_completed", 72, twoNames{either: 7, old: 4, own: 3}},
			{"order_completed", 44, twoNames{either: 3, own: 3}},
			{"sign_up", 37, twoNames{either: 4, old: 4}},
			{"sign_up", 9, twoNames{either: 2, own: 2}},
		} {
			if d := got[tc.kind][dayNumber(now)-tc.ago]; d != tc.want {
				t.Errorf("%s first, %s %d days ago = %v, want %v", kinds[0].kind, tc.kind, tc.ago, d, tc.want)
			}
		}
	}
}

func TestVisitorsByDay(t *testing.T) {
	f := setup(t)
	at := on(10, 9)
	f.insert(
		sentOnce("purchase", "u1", at), sentOnce("order_completed", "customer-1", at),
		sentOnce("page_view", "u2", at), sentOnce("purchase", "u2", at), sentOnce("page_view", "u3", at),
	)
	r := reader{ch: f.ch.Conn, project: Project{ID: projectID}, to: on(11, 0)}
	visitors, days, err := r.visitorsByDay(t.Context(), []sentKind{{kind: "order_completed"}, {kind: "pageview"}}, time.UTC)
	if err != nil {
		t.Fatalf("visitorsByDay: %v", err)
	}
	day := dayNumber(on(10, 0))
	if want := map[int32]int64{day: 4}; !maps.Equal(visitors, want) {
		t.Errorf("visitors = %v, want %v", visitors, want)
	}
	for kind, want := range map[string]twoNames{
		"order_completed": {visitors: 4, others: 2}, // u2 and u3
		"pageview":        {visitors: 4, others: 3}, // all but u3
	} {
		if got := days[kind]; !maps.Equal(got, map[int32]twoNames{day: want}) {
			t.Errorf("%s: days = %v, want %v on March 10", kind, got, want)
		}
	}
}

func TestStoppedEventsCountsDaysInTheProjectZone(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	f.insert(daily{kind: "a", n: 4, pool: 20, first: 36, last: 10}.events("", now)...)
	// 20:00 UTC on its last day is past midnight in Kolkata, a 28th day.
	f.insert(testutil.Event{Kind: "a", OccurTime: on(0, 20)})
	for zone, want := range map[string]int64{"UTC": 0, "Asia/Kolkata": 1} {
		c := f.check(Project{Timezone: zone}, now, stoppedEvents)
		if got := c.GetStoppedEvents().GetJudgedEventKindCount(); got != want {
			t.Errorf("in %s: judged = %d, want %d", zone, got, want)
		}
	}
}

func TestStoppedIn(t *testing.T) {
	f := setup(t)
	monday, nextMonday := on(9, 0), on(16, 0)
	ago := func(y int, m time.Month, d int) int {
		return int(nextMonday.Sub(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)) / day24)
	}
	january, thursday, friday := ago(2026, 1, 1), ago(2026, 3, 12), ago(2026, 3, 20)
	february, nextTuesday := ago(2026, 2, 9), ago(2026, 3, 17)
	web := map[string]string{"$platform": "web"}
	every := func(kind string, last int) daily {
		return daily{kind: kind, n: 20, pool: 20, first: january, last: last, auto: web}
	}
	// renew is sent by 5 others each time, so it can be silent for 28 days.
	renew := func(who string, day int) daily {
		return daily{kind: "renew", n: 5, pool: 5, first: day, last: day, who: who}
	}
	insert := func(project string, sent ...daily) {
		var events []testutil.Event
		for _, d := range sent {
			events = append(events, d.events(project, nextMonday.Add(13*time.Hour))...) // each day's at noon
		}
		f.insert(events...)
	}
	// These had stopped by the 9th, and more visitors sent each than any that stopped since.
	for i := range maxStopped {
		for _, day := range []int{ago(2025, 12, 1), ago(2026, 1, 5)} {
			insert(projectID, daily{kind: fmt.Sprintf("old-%d", i), n: 30, pool: 30, first: day, last: day, auto: web})
		}
	}
	// These were back on the 17th, and more visitors sent each than any that didn't come back.
	for i := range maxStopped {
		back := fmt.Sprintf("back-%d", i)
		insert(projectID, daily{kind: back, n: 21, pool: 21, first: february, last: thursday},
			daily{kind: back, n: 1, pool: 1, first: nextTuesday, last: nextTuesday})
	}
	insert(projectID,
		daily{kind: "page_view", n: 40, pool: 40, first: january, last: friday, auto: web},
		every("signup", thursday),
		every("form_submit", ago(2026, 3, 8)), // silent for half a day on the 9th
		every("export", ago(2026, 3, 4)),      // had stopped by the 9th
		every("invite", ago(2026, 3, 15)),     // the next week's
		every("share", thursday),
		daily{kind: "share", n: 20, pool: 20, first: ago(2026, 3, 18), last: friday}, // over two days after the 16th began
		every("upload", thursday), // which a bot and another project's visitor sent since
		daily{kind: "upload", n: 1, pool: 1, first: nextTuesday, last: nextTuesday, auto: map[string]string{"$bot": "true"}},
		every("login", thursday), // and since then under pug's own name
		daily{kind: "signin", n: 20, pool: 20, first: ago(2026, 3, 13), last: friday, auto: web},
		// Had stopped by the 9th, came back that day and stopped again.
		every("import", ago(2026, 3, 6)),
		daily{kind: "import", n: 20, pool: 20, first: ago(2026, 3, 9), last: ago(2026, 3, 9)},
		// The check reads 118 days, and only the last three of these are in them.
		renew("november", ago(2025, 11, 1)), renew("january", ago(2026, 1, 23)),
		renew("february", ago(2026, 2, 2)), renew("mid-february", ago(2026, 2, 12)),
	)
	insert("p_other", daily{kind: "upload", n: 1, pool: 1, first: nextTuesday, last: nextTuesday})
	insert("p_left", every("signup", thursday), daily{kind: "page_view", n: 40, pool: 40, first: january, last: thursday})
	// Nobody came in the week before, so on the 9th nothing could tell that its sign-ups had stopped.
	march1 := ago(2026, 3, 1)
	insert("p_back", every("signup", march1), daily{kind: "page_view", n: 40, pool: 40, first: january, last: march1},
		daily{kind: "page_view", n: 60, pool: 60, first: ago(2026, 3, 9), last: ago(2026, 3, 15)})

	project := Project{ID: projectID, CreateTime: time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	got, sure, err := f.svc.StoppedIn(t.Context(), project, monday, nextMonday)
	if err != nil || !sure {
		t.Fatalf("StoppedIn: sure: %t, %v", sure, err)
	}
	want := []Stopped{
		{Kind: "form_submit", Visitors: 20, LastSeen: on(8, 12), AutoCaptured: true},
		{Kind: "import", Visitors: 20, LastSeen: on(9, 12)},
		{Kind: "share", Visitors: 20, LastSeen: on(12, 12)},
		{Kind: "signup", Visitors: 20, LastSeen: on(12, 12)},
		{Kind: "upload", Visitors: 20, LastSeen: on(12, 12)},
		{Kind: "renew", Visitors: 15, LastSeen: time.Date(2026, 2, 12, 12, 0, 0, 0, time.UTC)},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("StoppedIn (-want +got):\n%s", diff)
	}

	project.ID = "p_left"
	if got, sure, err := f.svc.StoppedIn(t.Context(), project, monday, nextMonday); err != nil || !sure || len(got) > 0 {
		t.Errorf("StoppedIn of a project whose visitors left = %v, sure: %t, %v, want none", got, sure, err)
	}
	project.ID = "p_empty"
	if got, sure, err := f.svc.StoppedIn(t.Context(), project, monday, nextMonday); err != nil || !sure || len(got) > 0 {
		t.Errorf("StoppedIn of a project without events = %v, sure: %t, %v, want none", got, sure, err)
	}
	project.ID = "p_back"
	got, _, err = f.svc.StoppedIn(t.Context(), project, monday, nextMonday)
	want = []Stopped{{Kind: "signup", Visitors: 20, LastSeen: on(1, 12)}}
	if diff := cmp.Diff(want, got); err != nil || diff != "" {
		t.Errorf("StoppedIn of a project whose visitors came back: %v (-want +got):\n%s", err, diff)
	}
}

// What pug's own name took over goes by when the span began as well as by when it ended.
// Without the read that shows it, each event goes by its own name alone: one that was
// renamed in the span is listed, and one that was silent before it is not.
func TestStoppedInFollowsARename(t *testing.T) {
	f := setup(t)
	unread := NewService(&chdb.Conn{Conn: &withoutRead{Conn: f.ch.Conn.Conn, part: bothNames}}, nil)
	monday, nextMonday := on(9, 0), on(16, 0)
	const march3, march4, march9, march10 = 13, 12, 7, 6 // days before the 16th
	visits := daily{kind: "page_view", n: 20, pool: 20, first: 90}
	for i, tc := range []struct {
		name            string
		sent            []daily
		stopped, unread []string
	}{
		{"renamed in the span", []daily{
			{kind: "sign_up", n: 4, pool: 20, first: 90, last: march9}, {kind: "signup", n: 4, pool: 20, first: march10},
		}, nil, []string{"sign_up"}},
		{"renamed before it", []daily{
			{kind: "sign_up", n: 4, pool: 20, first: 90, last: march3}, {kind: "signup", n: 4, pool: 20, first: march4},
		}, nil, nil},
		// Too new to be judged by itself.
		{"renamed before it, and pug's name stopped in the span", []daily{
			{kind: "sign_up", n: 4, pool: 20, first: 90, last: march3}, {kind: "signup", n: 4, pool: 20, first: march4, last: march10},
		}, []string{"sign_up"}, nil},
		// That one was listed under its own name the week before.
		{"pug's name stopped before the span, a month after", []daily{
			{kind: "sign_up", n: 4, pool: 20, first: 90, last: 44}, {kind: "signup", n: 4, pool: 20, first: 43, last: march3},
		}, nil, nil},
		{"stopped before it", []daily{{kind: "sign_up", n: 4, pool: 20, first: 90, last: march3}}, nil, nil},
		{"both names, until each stopped", []daily{
			{kind: "sign_up", n: 4, pool: 20, first: 90, last: march9}, {kind: "signup", n: 4, pool: 20, first: 90, last: march10},
		}, []string{"signup"}, []string{"sign_up", "signup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := Project{ID: fmt.Sprintf("p_%d", i), Timezone: "UTC"}
			for _, d := range append(tc.sent, visits) {
				f.insert(d.events(project.ID, nextMonday.Add(13*time.Hour))...) // each day's at noon
			}
			for _, read := range []struct {
				svc  *Service
				sure bool
				want []string
			}{{f.svc, true, tc.stopped}, {unread, false, tc.unread}} {
				stopped, sure, err := read.svc.StoppedIn(t.Context(), project, monday, nextMonday)
				var got []string
				for _, s := range stopped {
					got = append(got, s.Kind)
				}
				if err != nil || sure != read.sure || !slices.Equal(got, read.want) {
					t.Errorf("StoppedIn = %v, sure: %t, %v, want %v, sure: %t", got, sure, err, read.want, read.sure)
				}
			}
		})
	}
}

// bothNames is in the SQL of the read of what came under two names, and in no other's.
const bothNames = "greatest(n, own_n)"

// withoutRead passes reads on to ClickHouse, except those whose SQL holds part: they
// fail, and left is how long each could have taken.
type withoutRead struct {
	chdriver.Conn
	part string
	left []time.Duration
}

func (c *withoutRead) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	if !strings.Contains(query, c.part) {
		return c.Conn.Query(ctx, query, args...)
	}
	deadline, _ := ctx.Deadline()
	c.left = append(c.left, time.Until(deadline))
	return nil, errRead
}

// When what came under both names can't be read, nobody knows whether an event was only
// renamed: the check doesn't judge it, StoppedIn says that it isn't sure, and the reads
// after that one keep their time.
func TestStoppedEventsWithoutTheReadOfBothNames(t *testing.T) {
	f := setup(t)
	monday, nextMonday := on(9, 0), on(16, 0)
	insert := func(project string, sent ...daily) {
		for _, d := range sent {
			f.insert(d.events(project, nextMonday.Add(13*time.Hour))...) // each day's at noon
		}
	}
	visits := daily{kind: "page_view", n: 8, pool: 20, first: 90}
	booked := daily{kind: "tour_booked", n: 4, pool: 20, first: 90, last: 5}
	insert("", visits, booked, daily{kind: "sign_up", n: 4, pool: 20, first: 90, last: 5}, daily{kind: "signup", n: 4, pool: 20, first: 4})
	ch := &withoutRead{Conn: f.ch.Conn.Conn, part: bothNames}
	f.svc = NewService(&chdb.Conn{Conn: ch}, nil)
	c := f.check(Project{}, nextMonday, stoppedEvents)
	if got := stoppedIn(c); len(got) != 1 || got[0].kind != "tour_booked" {
		t.Errorf("events = %v, want tour_booked alone", got)
	}
	if d := c.GetStoppedEvents(); d.GetStoppedEventKindCount() != 1 || d.GetJudgedEventKindCount() != 2 {
		t.Errorf("stopped = %d, judged = %d, want tour_booked, and page_view beside it", d.GetStoppedEventKindCount(), d.GetJudgedEventKindCount())
	}
	project := Project{ID: projectID, Timezone: "UTC"}
	got, sure, err := f.svc.StoppedIn(t.Context(), project, monday, nextMonday)
	if err != nil || sure || len(got) != 2 || got[0].Kind != "sign_up" || got[1].Kind != "tour_booked" {
		t.Errorf("StoppedIn = %v, sure: %t, %v, want sign_up and tour_booked, and not sure", got, sure, err)
	}
	if len(ch.left) != 2 || slices.Max(ch.left) > takeOverTimeout {
		t.Errorf("left for the read = %v, want %v at most, twice", ch.left, takeOverTimeout)
	}

	// One that pug has no name for needs no such read.
	project.ID = "p_own"
	insert(project.ID, visits, booked)
	got, sure, err = f.svc.StoppedIn(t.Context(), project, monday, nextMonday)
	if err != nil || !sure || len(got) != 1 || got[0].Kind != "tour_booked" || len(ch.left) != 2 {
		t.Errorf("StoppedIn = %v, sure: %t, %v, after %d such reads, want tour_booked for sure, without one", got, sure, err, len(ch.left)-2)
	}
}

func TestStoppedInFails(t *testing.T) {
	ch := &withoutRead{} // without any
	svc := NewService(&chdb.Conn{Conn: ch}, nil)
	if got, _, err := svc.StoppedIn(t.Context(), Project{ID: projectID}, on(9, 0), on(16, 0)); !errors.Is(err, errRead) {
		t.Errorf("StoppedIn = %v, %v, want the read's error", got, err)
	}
	if len(ch.left) != 1 || ch.left[0] > 15*time.Second || ch.left[0] < 13*time.Second {
		t.Errorf("left for its first read = %v, want 15 seconds", ch.left)
	}
	if got, _, err := svc.StoppedIn(t.Context(), Project{ID: projectID, Timezone: "Mars/Olympus"}, on(9, 0), on(16, 0)); err == nil {
		t.Errorf("StoppedIn in an unknown zone = %v, want an error", got)
	}
}

// No read of an empty project reaches these: only an overdue event makes the check
// count visitors, and what came under pug's own name if it has another, and only one
// that stopped makes StoppedIn look for it later. Only an event under another name
// than pug's makes the names check count it.
func TestLaterReadsAreLimitedAndCanFail(t *testing.T) {
	for name, read := range map[string]func(context.Context, reader) error{
		"visitorsByDay": func(ctx context.Context, r reader) error {
			_, _, err := r.visitorsByDay(ctx, nil, time.UTC)
			return err
		},
		"actionsByDay": func(ctx context.Context, r reader) error {
			k := sentBy(1)
			k.kind = "pageview"
			_, err := r.actionsByDay(ctx, []sentKind{k}, time.UTC)
			return err
		},
		"countNames": func(ctx context.Context, r reader) error {
			return r.countNames(ctx, []otherName{{kind: "pageview"}})
		},
		"stillSilent": func(ctx context.Context, r reader) error {
			_, err := r.stillSilent(ctx, []sentKind{{kind: "signup"}})
			return err
		},
	} {
		for _, partway := range []bool{false, true} {
			fake := &fakeClickHouse{partway: partway}
			if err := read(t.Context(), reader{ch: &chdb.Conn{Conn: fake}, to: on(10, 0)}); !errors.Is(err, errRead) {
				t.Errorf("partway %t: %s = %v, want the read's error", partway, name, err)
			}
			if len(fake.queries) != 1 || !strings.Contains(fake.queries[0], "max_memory_usage = 2147483648") {
				t.Errorf("%s: queries = %v, want one with a 2 GiB limit", name, fake.queries)
			}
		}
	}
}
