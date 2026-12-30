package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/autoprop"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// gapNow is when most traffic gap tests' pass runs: its blocks end at gapEnd.
var gapNow = gapEnd.Add(10 * time.Minute)

// blocks gives n(k) visitors over block k before end, for k from 0 to 30. who
// names them: each is new to the project.
func blocks(project, who string, end time.Time, n func(k int) int) []testutil.Event {
	var events []testutil.Event
	for k := 0; k <= len(gapCounts{}.blocks); k++ {
		if v := n(k); v > 0 {
			prefix := fmt.Sprintf("%s-%s-%d", who, end.Format("Jan2T15"), k)
			events = append(events, visits(project, prefix, v, blockStart(end, k), 24*time.Hour, "")...)
		}
	}
	return events
}

// stopped is n(k) for a project with 100 visitors in each of blocks 2 to 11,
// and quiet visitors in each of blocks 0 and 1.
func stopped(quiet int) func(int) int {
	return func(k int) int {
		switch {
		case k <= 1:
			return quiet
		case k <= 11:
			return 100
		default:
			return 0
		}
	}
}

// gapsOn is f's Service with the traffic gap switch on, for tests that run its
// passes. It has no build, unlike f.service's, so they fail when Pass sets none.
func (f *fixture) gapsOn() *Service {
	return NewService(f.ch.Conn, f.pg, f.notes, Config{TrafficGaps: true})
}

// gapPass runs svc's pass at now, and returns what the traffic gap source did.
func gapPass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	return passOf(t, svc, "traffic_gap", now)
}

// storedGap is a traffic gap note as stored.
type storedGap struct {
	groupKey, text, emoji, category string
	start, end                      time.Time
	details                         *annotationsv1.TrafficGapDetails
}

// gapNotes returns the project's traffic gap notes, oldest first.
func (f *fixture) gapNotes(t *testing.T, project string) []storedGap {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select group_key, text, emoji, category, start_time, end_time, details
		from annotations where project_id = $1 and origin = 'ORIGIN_TRAFFIC_GAP' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedGap
	for rows.Next() {
		var (
			n       storedGap
			details []byte
		)
		if err := rows.Scan(&n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.TrafficGapDetails{}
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

// oneGap returns the project's gap note, and fails unless it has one exactly.
func (f *fixture) oneGap(t *testing.T, project string) storedGap {
	t.Helper()
	got := f.gapNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d gap notes, want 1", len(got))
	}
	return got[0]
}

// checkGapSpan fails unless n spans [start, end).
func checkGapSpan(t *testing.T, n storedGap, start, end time.Time) {
	t.Helper()
	if !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("note spans [%s, %s), want [%s, %s)", n.start.UTC(), n.end.UTC(), start, end)
	}
}

// checkNoGap fails if the pass wrote anything, or the project has a note.
func (f *fixture) checkNoGap(t *testing.T, res Result, project string) {
	t.Helper()
	if res.Written != 0 || res.Extended != 0 {
		t.Errorf("result = %+v, want nothing written", res)
	}
	if n := f.countNotes(t, project); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

func TestTwoQuietDaysAreNoted(t *testing.T) {
	f := newFixture(t)
	p, falling := f.project(t, ""), f.project(t, "Pacific/Auckland")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	f.insert(t, blocks(falling, "human", gapEnd, func(k int) int {
		switch k {
		case 0:
			return 1
		case 1:
			return 6
		}
		return stopped(0)(k)
	})...)

	res := gapPass(t, f.gapsOn(), gapNow)
	if res.Candidates != 2 || res.Written != 2 || res.Extended != 0 {
		t.Errorf("result = %+v, want 2 candidates, 2 written", res)
	}
	n := f.oneGap(t, p)
	checkGapSpan(t, n, at(12, 12, 0), at(14, 12, 0))
	if want := "Visitors fell to 3 and 3 in two days from Mar 12, usually about 100 a day. Tracking may have stopped."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if n.groupKey != "project" || n.emoji != string(rune(0x26A0)) || n.category != "CATEGORY_DATA" {
		t.Errorf("group key, emoji, category = %q, %q, %q", n.groupKey, n.emoji, n.category)
	}
	if d := n.details; d.GetUsualDailyVisitorCount() != 100 || d.GetFirstWindowVisitorCount() != 3 ||
		d.GetSecondWindowVisitorCount() != 3 || d.GetVisitorCount() != 6 {
		t.Errorf("details = %v", d)
	}

	// The earlier window comes first, and it is Mar 13 already in Auckland.
	n = f.oneGap(t, falling)
	if want := "Visitors fell to 6 and 1 in two days from Mar 13, usually about 100 a day. Tracking may have stopped."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetFirstWindowVisitorCount() != 6 || d.GetSecondWindowVisitorCount() != 1 || d.GetVisitorCount() != 7 ||
		d.GetAverageDailyVisitors() != 3.5 {
		t.Errorf("details = %v", d)
	}
}

func TestOneQuietDayIsNotAGap(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		if k == 0 {
			return 3
		}
		return stopped(100)(k)
	})...)

	f.checkNoGap(t, gapPass(t, f.gapsOn(), gapNow), p)
}

func TestUsualUnderTwentyIsNotJudged(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		if k <= 1 {
			return 1
		}
		return 19
	})...)

	res := gapPass(t, f.gapsOn(), gapNow)
	if res.Candidates != 0 {
		t.Errorf("result = %+v, want no candidate", res)
	}
	f.checkNoGap(t, res, p)
}

// eachDay gives n(d) new visitors over day d from start, for d from 0 to days-1.
func eachDay(project string, start time.Time, days int, n func(d int) int) []testutil.Event {
	var events []testutil.Event
	for d := range days {
		events = append(events, visits(project, fmt.Sprintf("day%d", d), n(d), start.AddDate(0, 0, d), 24*time.Hour, "")...)
	}
	return events
}

// Nothing stopped on either project. Judged by its first days alone, each would
// get a note.
func TestNewProjectsFirstDaysAreNotAGap(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name  string
		start time.Time
		n     func(d int) int
	}{
		{"a busy launch day", at(10, 12, 0), func(d int) int {
			if d == 0 {
				return 500
			}
			return 50
		}},
		// Mar 9 is a Monday.
		{"quiet weekends", at(9, 0, 0), func(d int) int {
			if d%7 >= 5 {
				return 10
			}
			return 100
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, eachDay(p, c.start, 21, c.n)...)
			svc := f.gapsOn()
			for d := range 21 {
				gapPass(t, svc, c.start.AddDate(0, 0, d+1).Add(10*time.Minute))
			}
			for _, n := range f.gapNotes(t, p) {
				t.Errorf("[%s, %s) %s", n.start.UTC(), n.end.UTC(), n.text)
			}
		})
	}
}

// A project that stops in its first week is noted once it is nine days old.
func TestStopInTheFirstWeekIsNotedAtNineDays(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	start := at(2, 12, 0)
	f.insert(t, eachDay(p, start, 4, func(int) int { return 100 })...)
	svc := f.gapsOn()

	nine := start.AddDate(0, 0, 9)
	res := gapPass(t, svc, nine.Add(-time.Minute))
	if res.Candidates != 0 {
		t.Errorf("a pass before nine days = %+v, want no candidate", res)
	}
	f.checkNoGap(t, res, p)
	gapPass(t, svc, nine)
	checkGapSpan(t, f.oneGap(t, p), nine.AddDate(0, 0, -2), nine)
}

func TestEndOfShortSurgeIsNotAGap(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name string
		last int // the surge's earliest block
	}{
		// The week before is the usual 30 again, which holds against the
		// end of the surge on its own.
		{"five days", 6},
		// The surge covers the week before too, so only the smaller median
		// holds.
		{"a week", 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
				if k >= 2 && k <= c.last {
					return 300
				}
				return 30
			})...)

			gapPass(t, f.gapsOn(), gapNow)
			if n := f.countNotes(t, p); n != 0 {
				t.Errorf("%d notes, want none", n)
			}
		})
	}
}

// A campaign of two weeks is half of the history and all of the week before, so
// its visitors are the usual day. Back to 18 a day, as before it, the project has
// under a fifth of that, and nothing stopped.
func TestEndOfALongSurge(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name  string
		since int // visitors in each of the two days since it ended
		want  int
	}{
		{"back to normal", 18, 0},
		{"stopped", 3, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
				switch {
				case k <= 1:
					return c.since
				case k <= 15:
					return 100
				default:
					return 18
				}
			})...)

			gapPass(t, f.gapsOn(), gapNow)
			if n := f.countNotes(t, p); n != c.want {
				t.Errorf("%d notes, want %d", n, c.want)
			}
		})
	}
}

// The project's first events are older than the blocks a pass reads, so every
// block counts, the ones without visitors too.
func TestSilenceSinceFirstEventsCounts(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name string
		last int // the earliest block with visitors
		want int
	}{
		{"visitors in a quarter of the history", 8, 0},
		{"visitors in over half the history", 16, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, visits(p, "first", 5, blockStart(gapEnd, 40), 24*time.Hour, "")...)
			f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
				if k >= 2 && k <= c.last {
					return 100
				}
				return 0
			})...)

			gapPass(t, f.gapsOn(), gapNow)
			if n := f.countNotes(t, p); n != c.want {
				t.Errorf("%d notes, want %d", n, c.want)
			}
		})
	}
}

// Judged again with every block counted, an older project has a lower usual day,
// and that one is the note's.
func TestOlderProjectsUsualDayIsTheRejudgedOne(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, visits(p, "first", 5, blockStart(gapEnd, 40), 24*time.Hour, "")...)
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		switch {
		case k >= 2 && k <= 14:
			return 100
		case k >= 15 && k <= 18:
			return 30
		}
		return 0
	})...)

	gapPass(t, f.gapsOn(), gapNow)
	if got := f.oneGap(t, p).details.GetUsualDailyVisitorCount(); got != 30 {
		t.Errorf("usual day = %d, want 30", got)
	}
}

// The email about a gap draws these days, so each has to be in its place.
func TestGapNoteKeepsItsLastDays(t *testing.T) {
	f := newFixture(t)
	older, young := f.project(t, ""), f.project(t, "")
	// 42 visitors two days ago, one more on each day before, and one day with none.
	n := func(k int) int {
		switch {
		case k <= 1:
			return 1 + k
		case k == 6:
			return 0
		}
		return 40 + k
	}
	f.insert(t, blocks(older, "human", gapEnd, n)...)
	f.insert(t, blocks(young, "human", gapEnd, func(k int) int {
		if k > 9 {
			return 0
		}
		return n(k)
	})...)

	gapPass(t, f.gapsOn(), gapNow)
	for _, c := range []struct {
		name, project string
		want          []int64
	}{
		{"an older project", older, []int64{53, 52, 51, 50, 49, 48, 47, 0, 45, 44, 43, 42, 2, 1}},
		{"a project ten days old", young, []int64{49, 48, 47, 0, 45, 44, 43, 42, 2, 1}},
	} {
		if got := f.oneGap(t, c.project).details.GetDailyVisitorCounts(); !slices.Equal(got, c.want) {
			t.Errorf("%s: daily counts = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestGapNoteKeepsWhenItsLastVisitorCame(t *testing.T) {
	f := newFixture(t)
	empty, one := f.project(t, ""), f.project(t, "")
	for _, p := range []string{empty, one} {
		f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
	}
	f.insert(t, visits(one, "last", 1, at(13, 9, 40), time.Minute, "")...)

	gapPass(t, f.gapsOn(), gapNow)
	for _, c := range []struct {
		name, project string
		want          time.Time
	}{
		// The last of the 100 visitors on the day before the gap came at 11:45.
		{"no visitors on either day", empty, at(12, 11, 30)},
		{"one on the first day", one, at(13, 9, 30)},
	} {
		if got := f.oneGap(t, c.project).details.GetLastVisitorTime(); got == nil || !got.AsTime().Equal(c.want) {
			t.Errorf("%s: last visitor = %v, want %s", c.name, got, c.want)
		}
	}
}

// A second try of an email can come after its note has grown, and has to say what
// the first one said.
func TestExtendingAGapNoteKeepsItsFirstCounts(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	svc := f.gapsOn()
	gapPass(t, svc, gapNow)
	first := f.oneGap(t, p).details
	if len(first.GetDailyVisitorCounts()) != 12 || !first.HasLastVisitorTime() {
		t.Fatalf("details = %v, want 12 daily counts and a last visitor", first)
	}

	f.insert(t, visits(p, "later", 2, gapEnd.Add(time.Hour), time.Hour, "")...)
	if res := gapPass(t, svc, gapNow.Add(3*time.Hour)); res.Extended != 1 {
		t.Fatalf("a pass three hours on = %+v, want 1 extended", res)
	}
	want := proto.CloneOf(first)
	want.SetVisitorCount(first.GetVisitorCount() + 2)
	if got := f.oneGap(t, p).details; !proto.Equal(got, want) {
		t.Errorf("details = %v, want %v", got, want)
	}
}

func TestRecoveryStopsTheExtension(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	svc := f.gapsOn()

	gapPass(t, svc, gapNow)
	if res := gapPass(t, svc, gapNow.Add(time.Hour)); res.Written != 0 || res.Extended != 1 {
		t.Errorf("a pass an hour on = %+v, want 1 extended", res)
	}
	n := f.oneGap(t, p)
	checkGapSpan(t, n, at(12, 12, 0), at(14, 13, 0))
	if want := "Visitors far below usual from Mar 12 to 14, about 3 a day, usually about 100. Tracking may have stopped."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetUsualDailyVisitorCount() != 100 || d.GetFirstWindowVisitorCount() != 3 ||
		d.GetSecondWindowVisitorCount() != 3 || d.GetVisitorCount() != 6 {
		t.Errorf("details = %v", d)
	}

	f.insert(t, visits(p, "back", 100, gapEnd.Add(time.Hour), 6*time.Hour, "")...)
	if res := gapPass(t, svc, gapNow.Add(7*time.Hour)); res.Written != 0 || res.Extended != 0 {
		t.Errorf("a pass after the recovery = %+v, want nothing written", res)
	}
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(14, 13, 0))

	// Visitors stop again while the note is still live: it doesn't grow over
	// the recovery, and the second gap gets a note of its own.
	if res := gapPass(t, svc, gapNow.Add(32*time.Hour)); res.Written != 0 || res.Extended != 0 {
		t.Errorf("a pass a quiet day after the recovery = %+v, want nothing written", res)
	}
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(14, 13, 0))
	if res := gapPass(t, svc, gapNow.Add(55*time.Hour)); res.Written != 1 || res.Extended != 0 {
		t.Errorf("a pass two quiet days after the recovery = %+v, want 1 written", res)
	}
	notes := f.gapNotes(t, p)
	if len(notes) != 2 {
		t.Fatalf("%d gap notes, want 2", len(notes))
	}
	checkGapSpan(t, notes[0], at(12, 12, 0), at(14, 13, 0))
	checkGapSpan(t, notes[1], at(14, 19, 0), at(16, 19, 0))
}

// A note starts at a tenth of the usual day and goes on up to a fifth of it, so a
// few more visitors a day don't end it.
func TestLiveNoteGoesOnUpToAFifth(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(10))...)
	f.insert(t, eachDay(p, gapEnd, 3, func(int) int { return 20 })...)
	svc := f.gapsOn()

	for d := range 4 {
		gapPass(t, svc, gapNow.AddDate(0, 0, d))
	}
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(17, 12, 0))
}

// Two bursts of visitors an hour apart are one day's visitors for 23 hours, and
// then each block has one burst. A note that ended while the day had too many
// doesn't run on once neither block does, whether or not a pass saw that day.
func TestNoteStaysEndedAfterASmallRecovery(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name   string
		burst  int             // each burst's visitors; the usual day is 100
		passes []time.Duration // after the pass that writes the note
		end    time.Time
	}{
		{"over a fifth", 15, []time.Duration{90 * time.Minute, 2 * time.Hour, 25 * time.Hour}, at(14, 13, 30)},
		{"over a fifth, with no pass that day", 15, []time.Duration{25 * time.Hour}, at(14, 12, 0)},
		{"a fifth", 10, []time.Duration{90 * time.Minute, 2 * time.Hour, 25 * time.Hour}, at(15, 13, 0)},
		{"a fifth, with no pass that day", 10, []time.Duration{25 * time.Hour}, at(15, 13, 0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, slices.Concat(
				blocks(p, "human", gapEnd, stopped(0)),
				visits(p, "first", c.burst, gapEnd.Add(30*time.Minute), 10*time.Minute, ""),
				visits(p, "second", c.burst, gapEnd.Add(90*time.Minute), 10*time.Minute, ""),
			)...)
			svc := f.gapsOn()
			gapPass(t, svc, gapNow)
			for _, after := range c.passes {
				gapPass(t, svc, gapNow.Add(after))
			}
			checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), c.end)
		})
	}
}

// The same people come back each day. Each counts once in the note's visitors,
// and once a day in the average its text gives.
func TestLongerNoteGivesTheAverageOfItsDays(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
	for d := range 6 {
		f.insert(t, visits(p, "regular", 10, at(12+d, 12, 0), 24*time.Hour, "")...)
	}
	// The seventh day isn't over at the last pass, so the average leaves it out.
	f.insert(t, visits(p, "new", 1, at(18, 12, 0), 12*time.Hour, "")...)
	svc := f.gapsOn()

	for h := 0; h <= 108; h += 12 {
		gapPass(t, svc, gapNow.Add(time.Duration(h)*time.Hour))
		var visitors int64
		switch h {
		case 96:
			visitors = 10
		case 108:
			visitors = 11
		default:
			continue
		}
		n := f.oneGap(t, p)
		checkGapSpan(t, n, at(12, 12, 0), gapEnd.Add(time.Duration(h)*time.Hour))
		if want := "Visitors far below usual from Mar 12 to 18, about 10 a day, usually about 100. Tracking may have stopped."; n.text != want {
			t.Errorf("%d hours on, text = %q, want %q", h, n.text, want)
		}
		if got := n.details.GetVisitorCount(); got != visitors {
			t.Errorf("%d hours on, %d visitors over the note, want %d", h, got, visitors)
		}
		if got := n.details.GetAverageDailyVisitors(); got != 10 {
			t.Errorf("%d hours on, %v visitors a day on average, want 10", h, got)
		}
	}
}

func TestDeadProjectGetsOneNote(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
	svc := f.gapsOn()

	for d := range 41 {
		gapPass(t, svc, gapNow.Add(time.Duration(d)*24*time.Hour))
	}
	last := gapEnd.Add(40 * 24 * time.Hour)
	counts, err := reader{ch: f.ch.Conn}.readGapCounts(t.Context(), []string{p}, last)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := counts[p]; ok {
		t.Fatalf("the last pass read %+v for the project, want no rows", c)
	}
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), last)
}

// A few visitors still come each day. The note runs on by the usual day it
// stored, past the time the project's own has fallen to nothing, and counts no
// other project's visitors.
func TestTrickleKeepsTheNoteGrowing(t *testing.T) {
	f := newFixture(t)
	p, busy := f.project(t, ""), f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		if k == 1 {
			return 6
		}
		return stopped(1)(k)
	})...)
	svc := f.gapsOn()

	for d := range 10 {
		gapPass(t, svc, gapNow.AddDate(0, 0, d))
		day := gapEnd.AddDate(0, 0, d)
		f.insert(t, visits(p, fmt.Sprintf("few%d", d), 3, day, 24*time.Hour, "")...)
		f.insert(t, visits(busy, fmt.Sprintf("busy%d", d), 100, day, 24*time.Hour, "")...)
	}
	n := f.oneGap(t, p)
	checkGapSpan(t, n, at(12, 12, 0), at(23, 12, 0))
	if want := "Visitors far below usual from Mar 12 to 23, about 3 a day, usually about 100. Tracking may have stopped."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if d := n.details; d.GetUsualDailyVisitorCount() != 100 || d.GetFirstWindowVisitorCount() != 6 ||
		d.GetSecondWindowVisitorCount() != 1 || d.GetVisitorCount() != 34 {
		t.Errorf("details = %v, want a usual day of 100, windows of 6 and 1, and 34 visitors", d)
	}
}

// Three people open an app every 3 hours, with no page view and under cookieless
// ids. They are 3 visitors in each window, in the hours since, and in all.
func TestGapCountsEachVisitorOnce(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	events := blocks(p, "cookieless-human", gapEnd, stopped(0))
	for from := blockStart(gapEnd, 1); !from.After(gapEnd); from = from.Add(3 * time.Hour) {
		events = append(events, visits(p, "cookieless-regular", 3, from, 10*time.Minute, "")...)
	}
	for i := range events {
		events[i].Kind = "app_open"
	}
	f.insert(t, events...)
	svc := f.gapsOn()

	for _, after := range []time.Duration{0, time.Hour} {
		gapPass(t, svc, gapNow.Add(after))
		n := f.oneGap(t, p)
		checkGapSpan(t, n, at(12, 12, 0), gapEnd.Add(after))
		if d := n.details; d.GetFirstWindowVisitorCount() != 3 || d.GetSecondWindowVisitorCount() != 3 || d.GetVisitorCount() != 3 {
			t.Errorf("details = %v, want 3 visitors in each window and in all", d)
		}
	}
}

func TestDismissedGapNoteIsExtendedNotRewritten(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	svc := f.gapsOn()
	gapPass(t, svc, gapNow)
	var id string
	if err := f.pg.QueryRow(t.Context(), "select id from annotations where project_id = $1", p).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
		t.Fatal(err)
	}

	for d := 1; d <= 3; d++ {
		if res := gapPass(t, svc, gapNow.AddDate(0, 0, d)); res.Written != 0 || res.Extended != 1 {
			t.Errorf("day %d = %+v, want 1 extended", d, res)
		}
	}
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(17, 12, 0))
}

func TestGapNoteStopsGrowingAt90Days(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	start := gapEnd.Add(-90*24*time.Hour - time.Hour)
	if _, _, err := f.notes.WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  p,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
		GroupKey:   "project",
		EndedAfter: start,
		Span:       coreannotations.Span{Start: start, End: gapEnd.Add(-24 * time.Hour)},
		Text:       "Visitors far below usual",
		Details:    gapDetails(100, 3, 3, 6, 3),
		Emoji:      string(rune(0x26A0)),
		Category:   commonannotationsv1.Category_CATEGORY_DATA,
	}); err != nil {
		t.Fatal(err)
	}
	svc := f.gapsOn()

	if res := gapPass(t, svc, gapNow); res.Extended != 1 {
		t.Errorf("result = %+v, want 1 extended", res)
	}
	checkGapSpan(t, f.oneGap(t, p), start, start.Add(90*24*time.Hour))
	if res := gapPass(t, svc, gapNow.Add(time.Hour)); res.Written != 0 || res.Extended != 0 {
		t.Errorf("a pass past 90 days = %+v, want nothing written", res)
	}
	checkGapSpan(t, f.oneGap(t, p), start, start.Add(90*24*time.Hour))
}

func TestBotsDoNotHideAGap(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
	f.insert(t, tagged(blocks(p, "bot", gapEnd, func(k int) int {
		if k <= 11 {
			return 500
		}
		return 0
	}), autoprop.PropBot, "true")...)

	gapPass(t, f.gapsOn(), gapNow)
	checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(14, 12, 0))
}

func TestQuietWeekendsAreNotGaps(t *testing.T) {
	f := newFixture(t)
	for _, weekend := range []int{10, 0} {
		t.Run(fmt.Sprintf("%d visitors a day", weekend), func(t *testing.T) {
			p := f.project(t, "")
			var events []testutil.Event
			for day := at(-15, 0, 0); day.Before(at(19, 0, 0)); day = day.AddDate(0, 0, 1) { // Fri Feb 13 to Wed Mar 18
				n := 100
				switch {
				case day.Weekday() == time.Saturday || day.Weekday() == time.Sunday:
					n = weekend
				case !day.Before(at(17, 0, 0)): // Tue Mar 17 and Wed Mar 18
					n = 3
				}
				events = append(events, visits(p, day.Format("Jan2"), n, day, 24*time.Hour, "")...)
			}
			f.insert(t, events...)
			svc := f.gapsOn()

			// Blocks 0 and 1 are Sunday and Saturday.
			f.checkNoGap(t, gapPass(t, svc, at(16, 0, 10)), p)

			// Blocks 0 and 1 are Wednesday and Tuesday.
			if res := gapPass(t, svc, at(19, 0, 10)); res.Written != 1 {
				t.Errorf("result = %+v, want 1 written", res)
			}
			checkGapSpan(t, f.oneGap(t, p), at(17, 0, 0), at(19, 0, 0))
		})
	}
}

func TestGapSwitchOffWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)

	if res := gapPass(t, f.on(), gapNow); res.Written != 1 {
		t.Errorf("result = %+v, want 1 written", res)
	}
	if n := f.countNotes(t, p); n != 0 {
		t.Errorf("%d notes, want none", n)
	}
}

// pug loses every project's events for two days. None of them stopped, so none
// gets a note, not even while some are back and others aren't yet. One that did
// stop gets its note once the others have been back for a day. A note from before
// the loss goes on through it.
func TestProjectsThatFallTogetherGetNoNote(t *testing.T) {
	f := newFixture(t)
	dead, gone := f.project(t, ""), f.project(t, "")
	back := []string{f.project(t, ""), f.project(t, ""), f.project(t, "")}
	start, hundred := at(2, 12, 0), func(int) int { return 100 }
	events := slices.Concat(eachDay(dead, start, 8, hundred), eachDay(gone, start, 10, hundred))
	for _, p := range back {
		events = slices.Concat(events, eachDay(p, start, 10, hundred), visits(p, "back", 200, at(14, 13, 0), 48*time.Hour, ""))
	}
	f.insert(t, events...)
	svc := f.gapsOn()

	for _, c := range []struct {
		name     string
		now      time.Time
		want     Result
		heldBack string // in the pass's error, or empty for none
	}{
		{"the loss begins", at(12, 12, 10), Result{Candidates: 5, Written: 1}, ""},
		{"two days in", at(14, 12, 10), Result{Candidates: 5, Extended: 1, Skipped: 4}, "held back 4: 5 of 5 projects"},
		{"seven hours after it", at(14, 20, 10), Result{Candidates: 5, Extended: 1, Skipped: 1}, "held back 1: 5 of 5 projects"},
		{"a day later", at(15, 20, 10), Result{Candidates: 5, Written: 1, Extended: 1}, ""},
	} {
		res, err := svc.Pass(t.Context(), c.now)
		if got := res["traffic_gap"]; got != c.want {
			t.Errorf("%s: result = %+v, want %+v", c.name, got, c.want)
		}
		if c.heldBack == "" && err != nil || c.heldBack != "" && (err == nil || !strings.Contains(err.Error(), c.heldBack)) {
			t.Errorf("%s: error = %v, want %q", c.name, err, c.heldBack)
		}
	}
	checkGapSpan(t, f.oneGap(t, dead), at(10, 12, 0), at(15, 20, 0))
	checkGapSpan(t, f.oneGap(t, gone), at(13, 20, 0), at(15, 20, 0))
	for _, p := range back {
		if n := f.countNotes(t, p); n != 0 {
			t.Errorf("%d notes on a project whose events were lost, want none", n)
		}
	}
}

// A project too small to judge says nothing about pug, quiet or not.
func TestSmallProjectsDoNotCountAsFallen(t *testing.T) {
	f := newFixture(t)
	a, b, small := f.project(t, ""), f.project(t, ""), f.project(t, "")
	f.insert(t, slices.Concat(blocks(a, "human", gapEnd, stopped(0)), blocks(b, "human", gapEnd, stopped(0)),
		blocks(small, "human", gapEnd, func(k int) int { return min(stopped(0)(k), 19) }))...)

	if res := gapPass(t, f.gapsOn(), gapNow); res != (Result{Candidates: 2, Written: 2}) {
		t.Errorf("result = %+v, want 2 candidates, 2 written", res)
	}
}

// Older events can show that a project was quiet for most of its history, so it is
// due no note, and there is none to hold back. It still fell with the others.
func TestOnlyNotesThatAreDueAreHeldBack(t *testing.T) {
	f := newFixture(t)
	for range gapTogether {
		p := f.project(t, "")
		f.insert(t, visits(p, "first", 5, blockStart(gapEnd, 40), 24*time.Hour, "")...)
		f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
			if k >= 2 && k <= 8 {
				return 100
			}
			return 0
		})...)
	}
	svc := f.gapsOn()
	if res := gapPass(t, svc, gapNow); res != (Result{Candidates: 3}) {
		t.Errorf("result = %+v, want 3 candidates and nothing else", res)
	}

	f.insert(t, blocks(f.project(t, ""), "human", gapEnd, stopped(0))...)
	res, err := svc.Pass(t.Context(), gapNow)
	if got := res["traffic_gap"]; got != (Result{Candidates: 4, Skipped: 1}) {
		t.Errorf("result = %+v, want 4 candidates, 1 skipped", got)
	}
	if want := "held back 1: 4 of 4 projects"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
}

// With the switch off no one asked for the notes, so holding them back is logged
// and fails nothing.
func TestHoldingBackFailsOnlyWithTheSwitchOn(t *testing.T) {
	f := newFixture(t)
	for _, visitors := range []int{0, 0, 0, 100} {
		f.insert(t, blocks(f.project(t, ""), "human", gapEnd, stopped(visitors))...)
	}
	for _, c := range []struct {
		on         bool
		err        string
		errorLines int
	}{
		{false, "<nil>", 0},
		{true, "notes: start traffic gap notes: held back 3: 3 of 4 projects fell far below usual on the same day, " +
			"so pug itself may have lost their events; none is written until their visitors return, or for about four days", 1},
	} {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		res, err := f.service(Config{TrafficGaps: c.on}).Pass(t.Context(), gapNow)
		slog.SetDefault(prev)
		if got := fmt.Sprint(err); got != c.err {
			t.Errorf("on %t: error = %q, want %q", c.on, got, c.err)
		}
		if got := res["traffic_gap"]; got != (Result{Candidates: 4, Skipped: 3}) {
			t.Errorf("on %t: result = %+v, want 4 candidates, 3 skipped", c.on, got)
		}
		if n := strings.Count(logs.String(), "level=ERROR"); n != c.errorLines || !strings.Contains(logs.String(), "held back 3") {
			t.Errorf("on %t: %d error lines, want %d, and a line that says so:\n%s", c.on, n, c.errorLines, logs.String())
		}
	}
}

func TestOneProjectsFailureDoesNotStopTheRest(t *testing.T) {
	f := newFixture(t)
	refused, ok := f.project(t, ""), f.project(t, "")
	f.insert(t, slices.Concat(blocks(refused, "human", gapEnd, stopped(3)), blocks(ok, "human", gapEnd, stopped(3)))...)
	if _, err := f.pg.Exec(t.Context(), "alter table annotations add check (project_id <> '"+refused+"')"); err != nil {
		t.Fatal(err)
	}
	svc := f.service(Config{TrafficGaps: true})
	projects := []Project{{ID: refused, Loc: time.UTC}, {ID: ok, Loc: time.UTC}}

	if _, err := svc.trafficGaps(t.Context(), projects, gapNow); err == nil {
		t.Error("trafficGaps = nil, want the refused note's error")
	}
	f.oneGap(t, ok)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.trafficGaps(ctx, projects, gapNow); err == nil {
		t.Error("trafficGaps = nil with its first read failed, want the error")
	}
}

// Every read after the deadline fails too, so the projects left get one error
// together, not one each. When a step fails of the deadline, that is the error.
func TestGapsStopAtTheDeadline(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name    string
		during  bool // whether the first note's write is still waiting for a lock at the deadline
		written int
	}{
		{"after the first note", false, 1},
		{"during the first note's write", true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var projects []Project
			var events []testutil.Event
			for i := range 9 { // Under half of them stopped, or none would get a note.
				p := f.project(t, "")
				projects = append(projects, Project{ID: p, Loc: time.UTC})
				visitors := 100
				if i < 4 {
					visitors = 3
				}
				events = append(events, blocks(p, "human", gapEnd, stopped(visitors))...)
			}
			f.insert(t, events...)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.during {
				tx, err := f.pg.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
				if _, err := tx.Exec(t.Context(), "lock table annotations in exclusive mode"); err != nil {
					t.Fatal(err)
				}
				defer time.AfterFunc(time.Second, cancel).Stop()
			}
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(&logs, nil), msg: "pug note", do: cancel}))
			t.Cleanup(func() { slog.SetDefault(prev) })

			res, err := f.service(Config{TrafficGaps: true}).trafficGaps(ctx, projects, gapNow)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if res.Written != c.written {
				t.Errorf("%d notes written, want %d", res.Written, c.written)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs.String())
			}
		})
	}
}

// createdAt makes when the time the project was created.
func (f *fixture) createdAt(t *testing.T, project string, when time.Time) {
	t.Helper()
	if _, err := f.pg.Exec(t.Context(), "update projects set create_time = $1 where id = $2", when, project); err != nil {
		t.Fatal(err)
	}
}

// A device whose clock is wrong can date an event before the project existed. The
// blocks before then have no visitors because there was no project.
func TestEventsBeforeTheProjectDoNotHideAGap(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name string
		k    int // the block that holds the event
	}{
		{"in the blocks read", 25},
		{"before them", 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.createdAt(t, p, blockStart(gapEnd, 11))
			f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
			f.insert(t, visits(p, "wrong-clock", 1, blockStart(gapEnd, c.k), time.Hour, "")...)

			gapPass(t, f.gapsOn(), gapNow)
			checkGapSpan(t, f.oneGap(t, p), blockStart(gapEnd, 1), gapEnd)
		})
	}
}

// A project's first events often come in the half hour it was created in, whose
// bucket starts before the project does. This one was tried out then, silent for
// weeks, and had visitors for nine days.
func TestFirstEventsAsTheProjectWasCreatedCount(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	halfHour := blockStart(gapEnd, 60)
	f.createdAt(t, p, halfHour.Add(17*time.Minute))
	f.insert(t, visits(p, "try-out", 1, halfHour.Add(20*time.Minute), time.Minute, "")...)
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		if k >= 2 && k <= 10 {
			return 100
		}
		return 0
	})...)

	f.checkNoGap(t, gapPass(t, f.gapsOn(), gapNow), p)
}

// The block that starts with the half hour a project was created in starts before
// the project did, so it isn't history, even though the read for older events finds
// one in it. The usual day would be 1 with it, and is 100 without.
func TestBlockThatStartsBeforeTheProjectIsLeftOut(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	halfHour := blockStart(gapEnd, 12)
	f.createdAt(t, p, halfHour.Add(17*time.Minute))
	f.insert(t, visits(p, "try-out", 1, halfHour.Add(20*time.Minute), time.Minute, "")...)
	f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
		if k == 2 || k == 3 || k >= 7 && k <= 9 {
			return 100
		}
		return 0
	})...)

	gapPass(t, f.gapsOn(), gapNow)
	checkGapSpan(t, f.oneGap(t, p), blockStart(gapEnd, 1), gapEnd)
}

// ClickHouse takes 256 KiB of query text by default, about 10,900 project ids.
func TestGapCountsReadManyProjects(t *testing.T) {
	f := newFixture(t)
	first, last := f.project(t, ""), f.project(t, "")
	ids := []string{first}
	for i := range 12_000 {
		ids = append(ids, fmt.Sprintf("p%019d", i))
	}
	ids = append(ids, last)
	for _, p := range []string{first, last} {
		f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	}

	counts, err := reader{ch: f.ch.Conn}.readGapCounts(t.Context(), ids, gapEnd)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{first, last} {
		if got := counts[p].blocks[2]; got != 100 {
			t.Errorf("project %s has %d visitors in block 2, want 100", p, got)
		}
	}
}
