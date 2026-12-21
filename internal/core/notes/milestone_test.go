package notes

import (
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// bestNow is when most best day tests' pass runs: 18:00 UTC on March 14, their
// today.
var bestNow = at(14, 18, 0)

// everyDay gives n visitors on each March day from first to last, over 08:00 to
// 20:00 UTC, each new to the project unless an earlier call gave the same
// prefix. A day before March 1 is in February or earlier, as time.Date has it.
func everyDay(project, prefix string, n, first, last int) []testutil.Event {
	var events []testutil.Event
	for d := first; d <= last; d++ {
		events = append(events, visits(project, fmt.Sprintf("%s%d", prefix, d), n, at(d, 8, 0), 12*time.Hour, "")...)
	}
	return events
}

// morning gives n visitors on March d over 08:00 to 12:00 UTC, each new to the
// project.
func morning(project string, n, d int) []testutil.Event {
	return visits(project, fmt.Sprintf("morning%d", d), n, at(d, 8, 0), 4*time.Hour, "")
}

// milestonesOn is f's Service with the milestone switch on.
func (f *fixture) milestonesOn() *Service {
	return NewService(f.ch.Conn, f.pg, f.notes, Config{Milestones: true})
}

// milestonePass runs svc's pass at now, and returns what the milestone source
// did.
func milestonePass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res["milestone"]
}

// storedMilestone is a milestone note as stored.
type storedMilestone struct {
	groupKey, text, emoji, category string
	start, end                      time.Time
	details                         *annotationsv1.MilestoneDetails
}

// milestoneNotes returns the project's milestone notes, oldest first.
func (f *fixture) milestoneNotes(t *testing.T, project string) []storedMilestone {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select group_key, text, emoji, category, start_time, end_time, details
		from annotations where project_id = $1 and origin = 'ORIGIN_MILESTONE' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedMilestone
	for rows.Next() {
		var (
			n       storedMilestone
			details []byte
		)
		if err := rows.Scan(&n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.MilestoneDetails{}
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

// oneMilestone returns the project's milestone note, and fails unless it has
// one exactly.
func (f *fixture) oneMilestone(t *testing.T, project string) storedMilestone {
	t.Helper()
	got := f.milestoneNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d milestone notes, want 1", len(got))
	}
	return got[0]
}

// checkBestDay fails unless n is a best day note spanning [start, end) with
// text, its best day peak visitors on the day starting peakDay, past prev on
// the day starting prevDay, over days days.
func checkBestDay(t *testing.T, n storedMilestone, start, end time.Time, text string, peak int64, peakDay time.Time,
	prev int64, prevDay time.Time, mark int64, days int32,
) {
	t.Helper()
	if !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("note spans [%s, %s), want [%s, %s)", n.start.UTC(), n.end.UTC(), start, end)
	}
	if n.text != text {
		t.Errorf("text = %q, want %q", n.text, text)
	}
	if n.groupKey != bestDayKey || n.emoji != milestoneEmoji || n.category != commonannotationsv1.Category_CATEGORY_TRAFFIC.String() {
		t.Errorf("group key %q, emoji %q, category %s; want %q, a trophy and traffic", n.groupKey, n.emoji, n.category, bestDayKey)
	}
	d := n.details.GetBestDay()
	if d.GetPeakDayVisitorCount() != peak || !d.GetPeakDayStartTime().AsTime().Equal(peakDay) ||
		d.GetPreviousBestDayVisitorCount() != prev || !d.GetPreviousBestDayStartTime().AsTime().Equal(prevDay) ||
		d.GetMarkVisitorCount() != mark || d.GetDayCount() != days || d.GetHistoryCut() {
		t.Errorf("details = %v; want peak %d on %s, past %d on %s, mark %d, %d days, no history cut",
			d, peak, peakDay, prev, prevDay, mark, days)
	}
}

// checkNoMilestone fails if the pass wrote anything, or the project has a
// milestone note.
func (f *fixture) checkNoMilestone(t *testing.T, res Result, project string) {
	t.Helper()
	if res.Written != 0 || res.Extended != 0 {
		t.Errorf("result = %+v, want nothing written", res)
	}
	if got := f.milestoneNotes(t, project); len(got) != 0 {
		t.Errorf("%d milestone notes, want none: %+v", len(got), got)
	}
}

func TestBestDay(t *testing.T) {
	t.Run("a best day", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		res := milestonePass(t, svc, bestNow)
		if res.Candidates != 1 || res.Written != 1 {
			t.Errorf("result = %+v, want 1 candidate and 1 note", res)
		}
		// The last of the morning's visitors came at 11:50.
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	t.Run("a tenth more than the best day before", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		short, enough := f.project(t, ""), f.project(t, "")
		for _, p := range []string{short, enough} {
			f.insert(t, everyDay(p, "day", 20, -18, 13)...)
		}
		f.insert(t, morning(short, 21, 14)...)
		f.insert(t, morning(enough, 22, 14)...)
		res := milestonePass(t, svc, bestNow)
		if got := f.milestoneNotes(t, short); len(got) != 0 {
			t.Errorf("21 visitors past a best of 20: %d notes, want none", len(got))
		}
		if got := f.oneMilestone(t, enough); got.details.GetBestDay().GetPeakDayVisitorCount() != 22 {
			t.Errorf("22 visitors past a best of 20: details %v, want a best day of 22", got.details)
		}
		if res.Written != 1 {
			t.Errorf("result = %+v, want 1 note", res)
		}
	})

	t.Run("under 20 visitors", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 5, -18, 13)...)
		f.insert(t, morning(p, 19, 14)...)
		f.checkNoMilestone(t, milestonePass(t, svc, bestNow), p)
	})

	t.Run("under 28 days with visitors", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -13, 13)...) // 27 days
		f.insert(t, morning(p, 25, 14)...)
		f.checkNoMilestone(t, milestonePass(t, svc, bestNow), p)
	})

	t.Run("a bigger day before the last 28", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -30, 13)...)
		f.insert(t, everyDay(p, "big", 30, -20, -20)...)
		f.insert(t, morning(p, 25, 14)...)
		res := milestonePass(t, svc, bestNow)
		f.checkNoMilestone(t, res, p)
		if res.Candidates != 1 {
			t.Errorf("result = %+v, want the project a candidate by its last 28 days", res)
		}
	})

	t.Run("a mark no day before reached", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, everyDay(p, "more", 85, 1, 1)...) // 95 on March 1
		f.insert(t, morning(p, 101, 14)...)
		milestonePass(t, svc, bestNow)
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"First 100-visitor day: 101 visitors on Mar 14, past 95 on Mar 1.", 101, at(14, 0, 0), 95, at(1, 0, 0), 100, 1)
	})

	t.Run("the day grows", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "growing", 40, at(14, 8, 0), 8*time.Hour, "")...)
		// By noon, 20 of the 40 have come.
		milestonePass(t, svc, at(14, 12, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 20 visitors on Mar 14, past 10 on Mar 13.", 20, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		res := milestonePass(t, svc, at(14, 16, 30))
		if res.Extended != 1 {
			t.Errorf("result = %+v, want the note extended", res)
		}
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 16, 0),
			"Best day yet: 40 visitors on Mar 14, past 10 on Mar 13.", 40, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	t.Run("the next day's best extends it", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		more, fewer := f.project(t, ""), f.project(t, "")
		for _, p := range []string{more, fewer} {
			f.insert(t, everyDay(p, "day", 10, -18, 13)...)
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(more, 28, 15)...)  // a tenth more than 25
		f.insert(t, morning(fewer, 27, 15)...) // short of it
		res := milestonePass(t, svc, at(15, 18, 0))
		if res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want 1 note extended", res)
		}
		checkBestDay(t, f.oneMilestone(t, more), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 28 visitors on Mar 15, past 10 on Mar 13.", 28, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
		checkBestDay(t, f.oneMilestone(t, fewer), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	t.Run("events from before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "old", 1, at(14, 12, 0).AddDate(0, 0, -401), time.Minute, "")...)
		f.insert(t, morning(p, 101, 14)...)
		milestonePass(t, svc, bestNow)
		n := f.oneMilestone(t, p)
		if want := "Best day in over a year: 101 visitors on Mar 14, past 10 on Mar 13."; n.text != want {
			t.Errorf("text = %q, want %q", n.text, want)
		}
		if d := n.details.GetBestDay(); !d.GetHistoryCut() || d.GetMarkVisitorCount() != 0 {
			t.Errorf("details = %v, want the history cut and no mark", d)
		}
	})

	t.Run("in the project's zone", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "Asia/Kolkata")
		// 08:00 to 20:00 UTC is 13:30 to 01:30 in Kolkata, so a day's visitors
		// fall on two of its days; noon UTC is 17:30 there.
		for d := -18; d <= 13; d++ {
			f.insert(t, visits(p, fmt.Sprintf("noon%d", d), 10, at(d, 12, 0), time.Hour, "")...)
		}
		// 03:00 to 07:00 UTC is 08:30 to 12:30 in Kolkata, on March 14.
		f.insert(t, visits(p, "today", 25, at(14, 3, 0), 4*time.Hour, "")...)
		milestonePass(t, svc, at(14, 12, 30)) // 18:00 in Kolkata
		checkBestDay(t, f.oneMilestone(t, p), at(13, 18, 30), at(14, 7, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(13, 18, 30), 10, at(12, 18, 30), 0, 1)
	})

	t.Run("switched off", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		res := milestonePass(t, f.svc, bestNow)
		if res.Written != 1 {
			t.Errorf("result = %+v, want the note it would write counted", res)
		}
		if got := f.milestoneNotes(t, p); len(got) != 0 {
			t.Errorf("%d milestone notes with the switch off, want none", len(got))
		}
	})
}
