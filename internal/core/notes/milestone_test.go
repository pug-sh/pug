package notes

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/bursts"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// bestNow is when most best day tests' pass runs: 18:00 UTC on March 14, their
// today.
var bestNow = at(14, 18, 0)

// beforeThe400 is noon on Feb 6, 2025, the last day before the 400 that a best
// day on March 14 is judged against.
var beforeThe400 = at(14, 12, 0).AddDate(0, 0, -401)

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

// serverEvents is everyDay's visitors as a backend sends them: an event of its
// own kind, with no property of a page view's.
func serverEvents(project string, n, first, last int) []testutil.Event {
	events := everyDay(project, "server", n, first, last)
	for i := range events {
		events[i].Kind, events[i].Auto = "order_completed", map[string]string{}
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
	return f.service(Config{Milestones: true})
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
		// By noon, which a pass at 13:05 counts to, 20 of the 40 have come.
		milestonePass(t, svc, at(14, 13, 5))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 20 visitors on Mar 14, past 10 on Mar 13.", 20, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		res := milestonePass(t, svc, at(14, 17, 5))
		if res.Extended != 1 {
			t.Errorf("result = %+v, want the note extended", res)
		}
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 16, 0),
			"Best day yet: 40 visitors on Mar 14, past 10 on Mar 13.", 40, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	t.Run("a mark, as its note grows", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, everyDay(p, "more", 85, 1, 1)...) // 95 on March 1
		f.insert(t, visits(p, "growing", 120, at(14, 8, 0), 10*time.Hour, "")...)
		milestonePass(t, svc, at(14, 18, 5)) // counts to 17:00, by when 108 have come
		milestonePass(t, svc, at(14, 19, 5))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 18, 0),
			"First 100-visitor day: 120 visitors on Mar 14, past 95 on Mar 1.", 120, at(14, 0, 0), 95, at(1, 0, 0), 100, 1)
		f.insert(t, morning(p, 140, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 140 visitors on Mar 15, past 95 on Mar 1. No earlier day reached 100.",
			140, at(15, 0, 0), 95, at(1, 0, 0), 100, 2)
	})

	// The note's day then starts at another time. Noon UTC is 17:30 in Kolkata,
	// and 19:00 is 00:30 on the next day, which only joins the note once it is a
	// best day.
	t.Run("the project's zone changes", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		for d := -18; d <= 13; d++ {
			f.insert(t, visits(p, fmt.Sprintf("noon%d", d), 10, at(d, 12, 0), time.Hour, "")...)
		}
		f.insert(t, visits(p, "best", 25, at(14, 12, 0), time.Hour, "")...)
		milestonePass(t, svc, bestNow)
		if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", p); err != nil {
			t.Fatal(err)
		}
		f.insert(t, visits(p, "quiet", 5, at(14, 19, 0), time.Hour, "")...)
		milestonePass(t, svc, at(15, 2, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 13, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		f.insert(t, visits(p, "better", 55, at(15, 6, 0), time.Hour, "")...)
		milestonePass(t, svc, at(15, 12, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 7, 0),
			"Best days yet, Mar 14 to 15: 60 visitors on Mar 15, past 10 on Mar 13.", 60, at(14, 18, 30), 10, at(13, 0, 0), 0, 2)
	})

	// March 14 starts at 04:00 UTC in New York, where midnight UTC, the start the
	// note stored, is still March 13.
	t.Run("the project's zone changes to one whose days start later", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = 'America/New_York' where id = $1", p); err != nil {
			t.Fatal(err)
		}
		f.insert(t, visits(p, "morning14", 25, at(14, 19, 0), time.Hour, "")...) // the same visitors
		milestonePass(t, svc, at(14, 22, 0))
		n := f.oneMilestone(t, p)
		d := n.details.GetBestDay()
		if d.GetPeakDayVisitorCount() != 25 || !d.GetPeakDayStartTime().AsTime().Equal(at(14, 4, 0)) || !n.end.Equal(at(14, 20, 0)) {
			t.Errorf("note ends at %s with %v; want it to end at %s with 25 visitors on the day starting %s",
				n.end.UTC(), d, at(14, 20, 0), at(14, 4, 0))
		}
	})

	// The next pass is one that counts all of the day.
	t.Run("visitors after the day's last pass", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "evening", 25, at(14, 20, 0), time.Hour, "")...)
		milestonePass(t, svc, at(14, 23, 50))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 21, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		f.insert(t, visits(p, "evening", 25, at(14, 23, 51), 5*time.Minute, "")...) // the same visitors
		f.insert(t, visits(p, "night", 5, at(14, 23, 51), 5*time.Minute, "")...)
		milestonePass(t, svc, at(15, 1, 15))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 0, 0),
			"Best day yet: 30 visitors on Mar 14, past 10 on Mar 13.", 30, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	// A note holds 90 days at most, so a best day after them is none of its.
	t.Run("days noted only in their first half hours", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "first", 25, at(14, 0, 0), 5*time.Minute, "")...)
		milestonePass(t, svc, at(14, 1, 35)) // that day's only pass
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 0, 30),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		f.insert(t, visits(p, "second", 30, at(15, 0, 0), 30*time.Second, "")...)
		milestonePass(t, svc, at(15, 1, 35)) // and this day's
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 0, 30),
			"Best days yet, Mar 14 to 15: 30 visitors on Mar 15, past 10 on Mar 13.", 30, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
		f.insert(t, visits(p, "third", 40, at(16, 9, 0), time.Hour, "")...)
		milestonePass(t, svc, at(16, 12, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(16, 10, 0),
			"Best days yet, Mar 14 to 16: 40 visitors on Mar 16, past 10 on Mar 13.", 40, at(16, 0, 0), 10, at(13, 0, 0), 0, 3)
	})
	// New York's clocks go back an hour on Nov 1, so 90 times 24 hours from the
	// note's start end at 23:00 on its 90th day.
	t.Run("the 90th day, past a clock change", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p, ny := f.project(t, "America/New_York"), mustLoad(t, "America/New_York")
		nov := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, ny) }
		f.insert(t, visits(p, "89th", 25, nov(11).Add(8*time.Hour), 4*time.Hour, "")...)
		f.insert(t, visits(p, "90th", 40, nov(12).Add(8*time.Hour), 4*time.Hour, "")...)
		f.insert(t, visits(p, "late", 5, nov(12).Add(23*time.Hour), 50*time.Minute, "")...)
		first := time.Date(2026, 8, 15, 0, 0, 0, 0, ny)
		stored := annotationsv1.BestDay_builder{
			PeakDayVisitorCount:         proto.Int64(25),
			PeakDayStartTime:            timestamppb.New(nov(11)),
			PreviousBestDayVisitorCount: proto.Int64(10),
			PreviousBestDayStartTime:    timestamppb.New(first.AddDate(0, 0, -1)),
			DayCount:                    proto.Int32(89),
		}.Build()
		var res Result
		span := coreannotations.Span{Start: first, End: nov(11).Add(12 * time.Hour)}
		if err := svc.writeBestDay(t.Context(), Project{ID: p, Loc: ny}, nil, first, span, stored, &res); err != nil {
			t.Fatal(err)
		}
		milestonePass(t, svc, nov(13).Add(-2*time.Minute))
		milestonePass(t, svc, nov(13).Add(70*time.Minute))
		checkBestDay(t, f.oneMilestone(t, p), first, nov(13),
			"Best days yet, Aug 15 to Nov 12: 45 visitors on Nov 12, past 10 on Aug 14.", 45, nov(12), 10, first.AddDate(0, 0, -1), 0, 90)
	})
	t.Run("the 91st day", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 12)...)
		f.insert(t, morning(p, 25, 13)...)
		f.insert(t, morning(p, 40, 14)...)
		first := at(14, 0, 0).AddDate(0, 0, -90)
		stored := annotationsv1.BestDay_builder{
			PeakDayVisitorCount:         proto.Int64(25),
			PeakDayStartTime:            timestamppb.New(at(13, 0, 0)),
			PreviousBestDayVisitorCount: proto.Int64(10),
			PreviousBestDayStartTime:    timestamppb.New(first.AddDate(0, 0, -1)),
			DayCount:                    proto.Int32(90),
		}.Build()
		var res Result
		span := coreannotations.Span{Start: first, End: at(13, 12, 0)}
		if err := svc.writeBestDay(t.Context(), Project{ID: p, Loc: time.UTC}, nil, first, span, stored, &res); err != nil {
			t.Fatal(err)
		}
		milestonePass(t, svc, bestNow)
		n := f.oneMilestone(t, p)
		if !n.start.Equal(first) || !n.end.Equal(at(13, 12, 0)) || !proto.Equal(n.details.GetBestDay(), stored) {
			t.Errorf("note spans [%s, %s) with %v; want it as it was, [%s, %s) with %v",
				n.start.UTC(), n.end.UTC(), n.details, first, at(13, 12, 0), stored)
		}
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

	// Such as from an app that was offline. They can put an earlier one of the
	// note's days past its last, which goes on without taking that day's count.
	t.Run("visitors of the day before that come late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(p, 30, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 30 visitors on Mar 15, past 10 on Mar 13.", 30, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
		f.insert(t, visits(p, "late", 20, at(14, 13, 0), time.Hour, "")...)
		milestonePass(t, svc, at(15, 18, 5))
		const text = "Best days yet, Mar 14 to 15: 45 visitors on Mar 14, past 10 on Mar 13."
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 12, 0), text, 45, at(14, 0, 0), 10, at(13, 0, 0), 0, 2)
		if res := milestonePass(t, svc, at(15, 18, 10)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
		f.insert(t, visits(p, "evening", 10, at(15, 20, 0), 20*time.Minute, "")...)
		milestonePass(t, svc, at(15, 22, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 20, 30), text, 45, at(14, 0, 0), 10, at(13, 0, 0), 0, 2)
	})

	// March 16's 45 are a tenth more than March 15's 40, but March 14 had as many
	// by then.
	t.Run("visitors of two days before that come late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(p, 40, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		f.insert(t, visits(p, "late", 20, at(14, 13, 0), time.Hour, "")...)
		f.insert(t, morning(p, 45, 16)...)
		milestonePass(t, svc, at(16, 14, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 45 visitors on Mar 14, past 10 on Mar 13.", 45, at(14, 0, 0), 10, at(13, 0, 0), 0, 2)
		f.insert(t, visits(p, "afternoon", 5, at(16, 15, 0), time.Hour, "")...)
		milestonePass(t, svc, at(16, 18, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(16, 16, 0),
			"Best days yet, Mar 14 to 16: 50 visitors on Mar 16, past 10 on Mar 13.", 50, at(16, 0, 0), 10, at(13, 0, 0), 0, 3)
	})

	// That day is none of the note's, which keeps the best day before it as stored.
	t.Run("visitors of a day before the note's that come late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		f.insert(t, visits(p, "late", 30, at(13, 13, 0), time.Hour, "")...)
		if res := milestonePass(t, svc, bestNow.Add(5*time.Minute)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("result = %+v, want nothing written", res)
		}
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	// Mar 15's 30 pass the note's 25, but not the 40 that Mar 13 has by then.
	t.Run("late visitors put a day before the note's past the next day", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		past, within := f.project(t, ""), f.project(t, "")
		for _, p := range []string{past, within} {
			f.insert(t, everyDay(p, "day", 10, -18, 13)...)
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		for p, n := range map[string]int{past: 50, within: 30} {
			f.insert(t, visits(p, "late", 30, at(13, 13, 0), time.Hour, "")...)
			f.insert(t, morning(p, n, 15)...)
		}
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, past), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 50 visitors on Mar 15, past 10 on Mar 13.", 50, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
		checkBestDay(t, f.oneMilestone(t, within), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
	})

	// Short of it, a day is only the best in over a year, and claims no round
	// number the older day reached: 100 past 95 isn't a tenth more, so it gets no
	// note. Neither does a tie as the day grows make it the best yet.
	t.Run("a better day before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p, markOnly := f.project(t, ""), f.project(t, "")
		for project, n := range map[string]struct{ older, today int }{p: {118, 105}, markOnly: {100, 100}} {
			f.insert(t, everyDay(project, "day", 10, -18, 12)...)
			f.insert(t, morning(project, 95, 13)...)
			f.insert(t, visits(project, "old", n.older, beforeThe400, time.Minute, "")...)
			f.insert(t, morning(project, n.today, 14)...)
		}
		check := func(text string) {
			t.Helper()
			n := f.oneMilestone(t, p)
			if n.text != text {
				t.Errorf("text = %q, want %q", n.text, text)
			}
			if d := n.details.GetBestDay(); !d.GetHistoryCut() || d.GetMarkVisitorCount() != 0 {
				t.Errorf("details = %v, want the history cut and no mark", d)
			}
		}
		milestonePass(t, svc, bestNow)
		check("Best day in over a year: 105 visitors on Mar 14, past 95 on Mar 13.")
		f.insert(t, visits(p, "later", 13, at(14, 12, 0), time.Hour, "")...)
		milestonePass(t, svc, bestNow.Add(5*time.Minute))
		check("Best day in over a year: 118 visitors on Mar 14, past 95 on Mar 13.")
		if got := f.milestoneNotes(t, markOnly); len(got) != 0 {
			t.Errorf("100 visitors past 95, and 100 before the 400 days: %d notes, want none", len(got))
		}
	})

	// Past it, if only by a visitor, a day is the best of all, and the best before
	// it is the best older day, the latest of two alike.
	t.Run("past the best day before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p, markOnly, byOne := f.project(t, ""), f.project(t, ""), f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		for daysBefore, n := range map[int]int{20: 60, 10: 60, 0: 40} {
			f.insert(t, visits(p, fmt.Sprintf("old%d", daysBefore), n, beforeThe400.AddDate(0, 0, -daysBefore), time.Minute, "")...)
		}
		f.insert(t, morning(p, 120, 14)...)
		f.insert(t, everyDay(markOnly, "day", 10, -18, 12)...)
		f.insert(t, morning(markOnly, 95, 13)...)
		f.insert(t, visits(markOnly, "old", 96, beforeThe400, time.Minute, "")...)
		f.insert(t, morning(markOnly, 100, 14)...)
		f.insert(t, everyDay(byOne, "day", 10, -18, 12)...)
		f.insert(t, morning(byOne, 95, 13)...)
		f.insert(t, visits(byOne, "old", 104, beforeThe400, time.Minute, "")...)
		f.insert(t, morning(byOne, 105, 14)...)
		milestonePass(t, svc, bestNow)
		older := time.Date(2025, 2, 6, 0, 0, 0, 0, time.UTC)
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"First 100-visitor day: 120 visitors on Mar 14, past 60 on Jan 27, 2025.", 120, at(14, 0, 0), 60, older.AddDate(0, 0, -10), 100, 1)
		checkBestDay(t, f.oneMilestone(t, markOnly), at(14, 0, 0), at(14, 12, 0),
			"First 100-visitor day: 100 visitors on Mar 14, past 96 on Feb 6, 2025.", 100, at(14, 0, 0), 96, older, 100, 1)
		checkBestDay(t, f.oneMilestone(t, byOne), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 105 visitors on Mar 14, past 104 on Feb 6, 2025.", 105, at(14, 0, 0), 104, older, 0, 1)
	})
	t.Run("the next day passes the best day before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "old", 96, beforeThe400, time.Minute, "")...)
		f.insert(t, morning(p, 95, 14)...)
		milestonePass(t, svc, bestNow)
		if got, want := f.oneMilestone(t, p).text, "Best day in over a year: 95 visitors on Mar 14, past 10 on Mar 13."; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		f.insert(t, morning(p, 100, 15)...) // under a tenth more than 95 or 96, but the first 100
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 100 visitors on Mar 15, past 96 on Feb 6, 2025. No earlier day reached 100.",
			100, at(15, 0, 0), 96, time.Date(2025, 2, 6, 0, 0, 0, 0, time.UTC), 100, 2)
	})

	// 100 visitors aren't a tenth more than 95, nor the first 100.
	t.Run("the next day reaches a mark that the best day before the 400 days did", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "old", 120, beforeThe400, time.Minute, "")...)
		f.insert(t, morning(p, 95, 14)...)
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(p, 100, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		n := f.oneMilestone(t, p)
		if want := "Best day in over a year: 95 visitors on Mar 14, past 10 on Mar 13."; n.text != want || !n.end.Equal(at(14, 12, 0)) {
			t.Errorf("a note of %q that ends at %v, want %q, ending at noon on Mar 14", n.text, n.end, want)
		}
	})

	// A day before the 400 is one of the project's, like the rest. In Kolkata, 120
	// visitors from 19:00 UTC to 05:00 are one day's, on two days in UTC, and 120
	// from 13:30 UTC to 23:30 are two days', on one day in UTC. In Kathmandu, a day
	// starts at 18:00 UTC, with the half hour that holds its midnight, 18:15.
	t.Run("a day before the 400 days in the project's zone", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		oneDay, twoDays, midnight := f.project(t, "Asia/Kolkata"), f.project(t, "Asia/Kolkata"), f.project(t, "Asia/Kathmandu")
		for _, p := range []string{oneDay, twoDays, midnight} {
			for d := -18; d <= 12; d++ {
				f.insert(t, visits(p, fmt.Sprintf("noon%d", d), 10, at(d, 12, 0), time.Hour, "")...)
			}
			f.insert(t, visits(p, "best", 95, at(13, 3, 0), 4*time.Hour, "")...)
			f.insert(t, visits(p, "today", 101, at(14, 3, 0), 4*time.Hour, "")...)
		}
		old := at(14, 0, 0).AddDate(0, 0, -402)
		f.insert(t, visits(oneDay, "old", 120, old.Add(-5*time.Hour), 10*time.Hour, "")...)
		f.insert(t, visits(twoDays, "old", 120, old.Add(13*time.Hour+30*time.Minute), 10*time.Hour, "")...)
		f.insert(t, visits(midnight, "midnight", 50, old.Add(-6*time.Hour), 30*time.Minute, "")...)
		f.insert(t, visits(midnight, "old", 50, old.Add(12*time.Hour), time.Hour, "")...)
		milestonePass(t, svc, at(14, 12, 30)) // 18:00 in Kolkata
		if got := f.milestoneNotes(t, oneDay); len(got) != 0 {
			t.Errorf("101 visitors past 95, and 120 on a day before the 400: %d notes, want none: %s", len(got), got[0].text)
		}
		if got := f.milestoneNotes(t, midnight); len(got) != 0 {
			t.Errorf("101 visitors past 95, and 100 on a day before the 400, half of them at midnight: %d notes, want none: %s", len(got), got[0].text)
		}
		if got := f.milestoneNotes(t, twoDays); len(got) != 1 || got[0].text != "First 100-visitor day: 101 visitors on Mar 14, past 95 on Mar 13." {
			t.Errorf("101 visitors past 95, and 60 on each of two days before the 400: notes = %v, want the first day of 100", got)
		}
	})

	// Such as a wrong clock's: none of them was better than the best of the
	// 400, which is then the best of all.
	t.Run("no better day before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "old", 10, at(14, 12, 0).AddDate(0, 0, -401), time.Minute, "")...)
		f.insert(t, morning(p, 101, 14)...)
		milestonePass(t, svc, bestNow)
		n := f.oneMilestone(t, p)
		if want := "First 100-visitor day: 101 visitors on Mar 14, past 10 on Mar 13."; n.text != want {
			t.Errorf("text = %q, want %q", n.text, want)
		}
		if d := n.details.GetBestDay(); d.GetHistoryCut() || d.GetMarkVisitorCount() != 100 {
			t.Errorf("details = %v, want the mark of 100 and no history cut", d)
		}
	})

	// A wrong clock or an import dates events before the project existed. Their
	// days don't count toward the 28 it needs; the day it was created does.
	t.Run("events dated before the project's creation", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		days27, days28 := f.project(t, ""), f.project(t, "")
		f.created(t, days27, at(-13, 12, 0))
		f.created(t, days28, at(-14, 23, 30))
		for _, p := range []string{days27, days28} {
			f.insert(t, everyDay(p, "day", 10, -18, 13)...)
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		if got := f.milestoneNotes(t, days27); len(got) != 0 {
			t.Errorf("27 days with visitors since its creation: %d notes, want none", len(got))
		}
		if got := f.milestoneNotes(t, days28); len(got) != 1 {
			t.Errorf("28 days with visitors since its creation: %d notes, want 1", len(got))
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

	// A pass counts to the half hour 65 minutes before it, so a day's last half
	// hour is counted after the day, and the day is still judged with it.
	t.Run("in the day's last half hour", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, visits(p, "late", 25, at(14, 23, 35), 10*time.Minute, "")...)
		f.checkNoMilestone(t, milestonePass(t, svc, at(15, 1, 4)), p)
		milestonePass(t, svc, at(15, 1, 5))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(15, 0, 0),
			"Best day yet: 25 visitors on Mar 14, past 10 on Mar 13.", 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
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

// A best day leaves out the visitors of the bursts pug noted, on the days
// before it as on its own, and says so when a chart shows more than its counts.
func TestBestDayLeavesBurstsOut(t *testing.T) {
	const (
		text     = "Best day yet: 25 visitors on Mar 14, past 10 on Mar 13."
		textLess = "Best day yet: 25 visitors on Mar 14, past 10 on Mar 13, not counting likely automated ones."
	)
	// check fails unless n is a note of 25 visitors on Mar 14, past 10 the day
	// before, ending at end, that says whether bursts were left out.
	check := func(t *testing.T, n storedMilestone, end time.Time, leftOut bool) {
		t.Helper()
		want := text
		if leftOut {
			want = textLess
		}
		checkBestDay(t, n, at(14, 0, 0), end, want, 25, at(14, 0, 0), 10, at(13, 0, 0), 0, 1)
		if got := n.details.GetBestDay().GetBurstsLeftOut(); got != leftOut {
			t.Errorf("bursts_left_out = %t, want %t", got, leftOut)
		}
	}
	// seed gives a project 10 visitors a day up to Mar 13.
	seed := func(t *testing.T, f *fixture) string {
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		return p
	}

	t.Run("on the day", func(t *testing.T) {
		f := newFixture(t)
		people, bots := seed(t, f), seed(t, f)
		f.insert(t, morning(people, 25, 14)...)
		for _, p := range []string{people, bots} {
			f.burst(t, p, 100, at(14, 13, 0), 10*time.Minute)
		}
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, people), at(14, 13, 30), true)
		if got := f.milestoneNotes(t, bots); len(got) != 0 {
			t.Errorf("a day of 100 likely automated visitors: %d notes, want none: %s", len(got), got[0].text)
		}
	})

	t.Run("two on the day", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		f.burst(t, p, 100, at(14, 13, 0), 10*time.Minute)
		f.burst(t, p, 60, at(14, 15, 0), 10*time.Minute)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 15, 30), true)
	})

	// A pass at 18:00 counts to 16:30.
	t.Run("on the day, after the half hours counted", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		f.burst(t, p, 100, at(14, 16, 40), 10*time.Minute)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
	})

	t.Run("on the day in the project's zone", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "Asia/Kolkata")
		for d := -18; d <= 13; d++ {
			f.insert(t, visits(p, fmt.Sprintf("noon%d", d), 10, at(d, 12, 0), time.Hour, "")...)
		}
		f.burst(t, p, 100, at(13, 19, 0), 10*time.Minute)                     // 00:30 on Mar 14 in Kolkata
		f.insert(t, visits(p, "today", 25, at(14, 3, 0), 4*time.Hour, "")...) // 08:30 to 12:30 there
		milestonePass(t, f.milestonesOn(), at(14, 12, 30))                    // 18:00 there
		checkBestDay(t, f.oneMilestone(t, p), at(13, 18, 30), at(14, 7, 0), textLess, 25, at(13, 18, 30), 10, at(12, 18, 30), 0, 1)
	})

	// The note's day then starts before the note does: at 00:00 on Mar 14 in
	// Kolkata, which is 18:30 the day before.
	t.Run("on the day, once the project's zone changed", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		for d := -18; d <= 13; d++ {
			f.insert(t, visits(p, fmt.Sprintf("noon%d", d), 10, at(d, 12, 0), time.Hour, "")...)
		}
		f.insert(t, visits(p, "today", 25, at(14, 12, 0), time.Hour, "")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 13, 0), false)
		if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", p); err != nil {
			t.Fatal(err)
		}
		f.burst(t, p, 100, at(14, 16, 40), 10*time.Minute)
		milestonePass(t, f.milestonesOn(), at(15, 2, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 17, 0), textLess, 25, at(13, 18, 30), 10, at(13, 0, 0), 0, 1)
	})

	t.Run("as the burst pass notes them", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		f.insert(t, visits(p, "bots", 100, at(14, 13, 0), 10*time.Minute, "")...)
		burstPass := bursts.NewService(f.ch.Conn, f.notes, bursts.Config{Enabled: true})
		if res, err := burstPass.Pass(t.Context(), at(14, 13, 12)); err != nil || res.Noted != 1 {
			t.Fatalf("burst pass = %+v, %v; want 1 burst noted", res, err)
		}
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 13, 30), true)
	})

	t.Run("on a day before", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.burst(t, p, 100, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), true)
		f.insert(t, visits(p, "evening", 5, at(14, 18, 0), 20*time.Minute, "")...)
		milestonePass(t, f.milestonesOn(), at(14, 19, 35))
		if got, want := f.oneMilestone(t, p).text, "Best day yet: 30 visitors on Mar 14, past 10 on Mar 13, not counting likely automated ones."; got != want {
			t.Errorf("once the day grew, text = %q, want %q", got, want)
		}
	})

	t.Run("on a day only the longer history reaches", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.burst(t, p, 100, at(-36, 13, 0), 10*time.Minute) // Jan 23
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), true)
	})

	// A chart shows 18 visitors on Mar 10, between the two counts of the note.
	t.Run("on a day that was the best before with them", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.burst(t, p, 8, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), true)
	})

	// 40 of the 100 came on Mar 9 and 60 on Mar 10, so either day had 20 people
	// at most.
	t.Run("across midnight between two days before", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.burst(t, p, 100, at(9, 23, 52), 20*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 25 visitors on Mar 14, past 20 on Mar 10, not counting likely automated ones.",
			25, at(14, 0, 0), 20, at(10, 0, 0), 0, 1)
	})

	// Mar 10 shows 40 visitors with its burst's, fewer than the best day before.
	t.Run("on a day below a better one before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, visits(p, "old", 60, beforeThe400, time.Minute, "")...)
		f.burst(t, p, 30, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 80, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 12, 0),
			"Best day yet: 80 visitors on Mar 14, past 60 on Feb 6, 2025.", 80, at(14, 0, 0), 60, time.Date(2025, 2, 6, 0, 0, 0, 0, time.UTC), 0, 1)
	})

	t.Run("a day of nobody else isn't one of the 28", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -13, 13)...) // 27 days
		f.burst(t, p, 100, at(-20, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		f.checkNoMilestone(t, milestonePass(t, f.milestonesOn(), bestNow), p)
	})

	// Mar 10 has fewer visitors than Mar 13 even with its burst's.
	t.Run("on a day that wasn't the best with them", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 1, -18, 12)...)
		f.insert(t, everyDay(p, "day", 10, 13, 13)...)
		f.burst(t, p, 8, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, f.milestonesOn(), bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
	})

	// Someone who dismisses a burst note says that its visitors were people.
	t.Run("a dismissed burst note", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		id := f.burst(t, p, 100, at(14, 13, 0), 10*time.Minute)
		if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
			t.Fatal(err)
		}
		milestonePass(t, f.milestonesOn(), bestNow)
		if got, want := f.oneMilestone(t, p).text, "First 100-visitor day: 100 visitors on Mar 14, past 10 on Mar 13."; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
	})

	// Its visitors count again. The note goes on saying that some are left out:
	// it can't tell whether that was on this day or on the best one before it.
	t.Run("a burst note dismissed later", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		id := f.burst(t, p, 100, at(14, 13, 0), 10*time.Minute)
		milestonePass(t, svc, bestNow)
		check(t, f.oneMilestone(t, p), at(14, 13, 30), true)
		if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
			t.Fatal(err)
		}
		milestonePass(t, svc, bestNow.Add(5*time.Minute))
		n := f.oneMilestone(t, p)
		if want := "First 100-visitor day: 125 visitors on Mar 14, past 10 on Mar 13, not counting likely automated ones."; n.text != want {
			t.Errorf("text = %q, want %q", n.text, want)
		}
	})

	// A chart shows 110 visitors on Mar 10, and the note keeps the 10 of Mar 13
	// as the best day before it.
	t.Run("a burst note of a day before dismissed later", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		id := f.burst(t, p, 100, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
			t.Fatal(err)
		}
		f.insert(t, visits(p, "evening", 5, at(14, 18, 0), 20*time.Minute, "")...)
		milestonePass(t, svc, at(14, 19, 35))
		n := f.oneMilestone(t, p)
		if want := "Best day yet: 30 visitors on Mar 14, past 10 on Mar 13, not counting likely automated ones."; n.text != want {
			t.Errorf("text = %q, want %q", n.text, want)
		}
		if !n.details.GetBestDay().GetBurstsLeftOut() {
			t.Error("bursts_left_out = false after the day grew, want true")
		}
	})

	// Mar 10 then had 110 people, more than Mar 15's 30.
	t.Run("a burst note of a day before dismissed before the next day", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		id := f.burst(t, p, 100, at(10, 13, 0), 10*time.Minute)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
			t.Fatal(err)
		}
		f.insert(t, morning(p, 30, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		check(t, f.oneMilestone(t, p), at(14, 12, 0), true)
	})

	// The note doesn't tell that 95 of the 100 came after midnight, so all 100
	// are left out of both days.
	t.Run("across midnight", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, visits(p, "before", 5, at(13, 23, 0), time.Hour, "")...)
		f.insert(t, visits(p, "after", 95, at(14, 0, 0), 10*time.Minute, "")...)
		f.burstNote(t, p, 100, at(13, 23, 0), at(14, 0, 9))
		f.checkNoMilestone(t, milestonePass(t, f.milestonesOn(), bestNow), p)
	})

	// All 100 are left out of a day that had 40 of them, which would take its 25
	// other visitors too. The note keeps those, on that day and the next, and a
	// chart shows 65.
	t.Run("across midnight after the note", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
		f.burst(t, p, 100, at(14, 23, 52), 20*time.Minute)
		for _, now := range []time.Time{at(15, 1, 10), at(15, 1, 40)} {
			milestonePass(t, svc, now)
			check(t, f.oneMilestone(t, p), at(15, 0, 0), true)
		}
	})

	// As when they reach pug late. Neither the note's count nor its end moves, and a
	// chart shows 75.
	t.Run("in half hours the note had counted", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
		f.burst(t, p, 50, at(14, 9, 0), 10*time.Minute)
		if res := milestonePass(t, svc, bestNow.Add(5*time.Minute)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want the note extended", res)
		}
		check(t, f.oneMilestone(t, p), at(14, 12, 0), true)
		if res := milestonePass(t, svc, bestNow.Add(10*time.Minute)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
	})

	// Neither note's count nor its end moves. On Mar 10 a chart then shows 18
	// visitors in one project, more than the 10 its note says Mar 14 passed, and 9
	// in the other.
	t.Run("on a day before, after the note", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		more, fewer := seed(t, f), f.project(t, "")
		f.insert(t, everyDay(fewer, "day", 1, -18, 12)...)
		f.insert(t, everyDay(fewer, "day", 10, 13, 13)...)
		for _, p := range []string{more, fewer} {
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		for _, p := range []string{more, fewer} {
			check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
			f.burst(t, p, 8, at(10, 13, 0), 10*time.Minute)
		}
		if res := milestonePass(t, svc, bestNow.Add(5*time.Minute)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want one note extended", res)
		}
		check(t, f.oneMilestone(t, more), at(14, 12, 0), true)
		check(t, f.oneMilestone(t, fewer), at(14, 12, 0), false)
	})

	// A chart shows 100 visitors on Mar 10, more than the 95 that the note first
	// says Mar 14 passed, but fewer than the 118 that it says once it has 125.
	t.Run("on a day before, as the note passes a better one before the 400 days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 12)...)
		f.insert(t, morning(p, 95, 13)...)
		f.insert(t, visits(p, "old", 118, beforeThe400, time.Minute, "")...)
		f.insert(t, morning(p, 105, 14)...)
		milestonePass(t, svc, bestNow)
		if got, want := f.oneMilestone(t, p).text, "Best day in over a year: 105 visitors on Mar 14, past 95 on Mar 13."; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		f.burst(t, p, 90, at(10, 13, 0), 10*time.Minute)
		f.insert(t, visits(p, "afternoon", 20, at(14, 13, 0), time.Hour, "")...)
		milestonePass(t, svc, bestNow.Add(5*time.Minute))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 14, 0),
			"Best day yet: 125 visitors on Mar 14, past 118 on Feb 6, 2025.", 125, at(14, 0, 0), 118, time.Date(2025, 2, 6, 0, 0, 0, 0, time.UTC), 0, 1)
	})

	// The burst pass can take 63 minutes to count a visitor in a note, so no pass
	// counts one before.
	t.Run("before the burst pass noted them", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		people, bots := seed(t, f), seed(t, f)
		for _, p := range []string{people, bots} {
			f.insert(t, visits(p, "rush", 100, at(14, 17, 30), 10*time.Minute, "")...)
		}
		milestonePass(t, svc, at(14, 19, 4))
		for _, p := range []string{people, bots} {
			if got := f.milestoneNotes(t, p); len(got) != 0 {
				t.Errorf("a pass 64 minutes after their half hour: %d notes, want none: %s", len(got), got[0].text)
			}
		}
		f.burstNote(t, bots, 100, at(14, 17, 30), at(14, 17, 40))
		milestonePass(t, svc, at(14, 19, 5))
		if got, want := f.oneMilestone(t, people).text, "First 100-visitor day: 100 visitors on Mar 14, past 10 on Mar 13."; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		if got := f.milestoneNotes(t, bots); len(got) != 0 {
			t.Errorf("a day of 100 likely automated visitors: %d notes, want none: %s", len(got), got[0].text)
		}
	})

	// A pass counts a running burst's visitors to 65 minutes before it, and leaves
	// out all that the burst has by now. The note keeps its 25, and a chart shows
	// more from the first of them on.
	t.Run("while a burst runs", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
		f.burst(t, p, 100, at(14, 18, 20), 40*time.Minute) // 25 of them by 18:30
		milestonePass(t, svc, at(14, 19, 35))
		check(t, f.oneMilestone(t, p), at(14, 18, 30), true)
		milestonePass(t, svc, at(14, 20, 5))
		check(t, f.oneMilestone(t, p), at(14, 19, 0), true)
	})

	// As after an outage of the burst pass. The note keeps the 125 it counted, and
	// Mar 15's 40 have to pass those, not the 25 people of Mar 14.
	t.Run("noted only after the note counted them", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		f.insert(t, visits(p, "bots", 100, at(14, 13, 0), 10*time.Minute, "")...)
		milestonePass(t, svc, bestNow)
		f.burstNote(t, p, 100, at(14, 13, 0), at(14, 13, 9))
		f.insert(t, morning(p, 40, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, p), at(14, 0, 0), at(14, 13, 30),
			"First 100-visitor day: 125 visitors on Mar 14, past 10 on Mar 13.", 125, at(14, 0, 0), 10, at(13, 0, 0), 100, 1)
	})

	t.Run("on the day after a best day", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		people, bots := seed(t, f), seed(t, f)
		for _, p := range []string{people, bots} {
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(people, 28, 15)...)
		f.insert(t, morning(bots, 12, 15)...)
		for _, p := range []string{people, bots} {
			f.burst(t, p, 100, at(15, 13, 0), 10*time.Minute)
		}
		milestonePass(t, svc, at(15, 18, 0))
		checkBestDay(t, f.oneMilestone(t, people), at(14, 0, 0), at(15, 13, 30),
			"Best days yet, Mar 14 to 15: 28 visitors on Mar 15, past 10 on Mar 13, not counting likely automated ones.",
			28, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
		check(t, f.oneMilestone(t, bots), at(14, 12, 0), false)
	})

	t.Run("on the first of two best days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		many, few := seed(t, f), seed(t, f)
		for _, p := range []string{many, few} {
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		// No pass runs until the next day, which has no burst. On Mar 14 a chart
		// then shows 125 visitors in one project, still more than the note's 28, and
		// 27 in the other.
		for p, n := range map[string]int{many: 100, few: 2} {
			check(t, f.oneMilestone(t, p), at(14, 12, 0), false)
			f.burst(t, p, n, at(14, 20, 0), 10*time.Minute)
			f.insert(t, morning(p, 28, 15)...)
		}
		milestonePass(t, svc, at(15, 18, 0))
		for p, want := range map[string]string{
			many: "Best days yet, Mar 14 to 15: 28 visitors on Mar 15, past 10 on Mar 13, not counting likely automated ones.",
			few:  "Best days yet, Mar 14 to 15: 28 visitors on Mar 15, past 10 on Mar 13.",
		} {
			n := f.oneMilestone(t, p)
			if n.text != want {
				t.Errorf("text = %q, want %q", n.text, want)
			}
			if got := n.details.GetBestDay().GetBurstsLeftOut(); got != (p == many) {
				t.Errorf("bursts_left_out = %t once the next day is the best, want %t", got, p == many)
			}
		}
	})

	// Late visitors make Mar 14 the note's best day, and a chart shows 130 on
	// Mar 15.
	t.Run("on the day after the best of two", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, morning(p, 25, 14)...)
		milestonePass(t, svc, bestNow)
		f.insert(t, morning(p, 30, 15)...)
		milestonePass(t, svc, at(15, 18, 0))
		f.insert(t, visits(p, "late", 20, at(14, 13, 0), time.Hour, "")...)
		f.burst(t, p, 100, at(15, 16, 0), 10*time.Minute)
		milestonePass(t, svc, at(15, 19, 0))
		n := f.oneMilestone(t, p)
		checkBestDay(t, n, at(14, 0, 0), at(15, 16, 30),
			"Best days yet, Mar 14 to 15: 45 visitors on Mar 14, past 10 on Mar 13, not counting likely automated ones.",
			45, at(14, 0, 0), 10, at(13, 0, 0), 0, 2)
		if !n.details.GetBestDay().GetBurstsLeftOut() {
			t.Error("bursts_left_out = false, want true")
		}
	})

	// The two bursts can have been the same 20 visitors in part, so Mar 14 had
	// from 25 to 45 people.
	t.Run("two on the first of two best days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		past, within := seed(t, f), seed(t, f)
		for _, p := range []string{past, within} {
			f.insert(t, morning(p, 25, 14)...)
		}
		milestonePass(t, svc, bestNow)
		for _, p := range []string{past, within} {
			f.insert(t, morning(p, 30, 15)...)
		}
		milestonePass(t, svc, at(15, 18, 0))
		for p, n := range map[string]int{past: 50, within: 40} {
			f.burst(t, p, 40, at(14, 20, 0), 10*time.Minute)
			f.burst(t, p, 20, at(14, 21, 0), 10*time.Minute)
			f.insert(t, morning(p, n, 16)...)
		}
		milestonePass(t, svc, at(16, 18, 0))
		checkBestDay(t, f.oneMilestone(t, past), at(14, 0, 0), at(16, 12, 0),
			"Best days yet, Mar 14 to 16: 50 visitors on Mar 16, past 10 on Mar 13, not counting likely automated ones.",
			50, at(16, 0, 0), 10, at(13, 0, 0), 0, 3)
		checkBestDay(t, f.oneMilestone(t, within), at(14, 0, 0), at(15, 12, 0),
			"Best days yet, Mar 14 to 15: 30 visitors on Mar 15, past 10 on Mar 13, not counting likely automated ones.",
			30, at(15, 0, 0), 10, at(13, 0, 0), 0, 2)
	})
}

// A burst's note doesn't tell all that leaving its visitors out of a day takes.
// A day before keeps every visitor who may be a person, so that a lesser day
// after it is never the best yet.
func TestBestDayAfterABurstOnABetterDay(t *testing.T) {
	// seed gives a project 10 visitors a day up to Mar 13, and 40 more on Mar 10.
	seed := func(t *testing.T, f *fixture) string {
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		f.insert(t, morning(p, 40, 10)...)
		return p
	}
	for _, c := range []struct {
		name  string
		burst func(t *testing.T, f *fixture, p string)
	}{
		{"within the day", func(t *testing.T, f *fixture, p string) {
			f.burst(t, p, 100, at(10, 13, 0), 10*time.Minute)
		}},
		{"half of it past the day's midnight", func(t *testing.T, f *fixture, p string) {
			f.burst(t, p, 100, at(10, 23, 50), 20*time.Minute)
		}},
		{"most of it past the day's midnight", func(t *testing.T, f *fixture, p string) {
			f.burst(t, p, 100, at(10, 23, 59), 20*time.Minute)
		}},
		{"its visitors in two setups' notes", func(t *testing.T, f *fixture, p string) {
			f.burst(t, p, 100, at(10, 13, 0), 10*time.Minute)
			f.burstNote(t, p, 100, at(10, 13, 1), at(10, 13, 9))
		}},
		// A cookieless id is the same all day, and each note counts it as new.
		{"its cookieless visitors in two notes hours apart", func(t *testing.T, f *fixture, p string) {
			f.insert(t, visits(p, "cookieless-fleet", 100, at(10, 9, 0), 10*time.Minute, "")...)
			f.insert(t, visits(p, "cookieless-fleet", 100, at(10, 15, 0), 10*time.Minute, "")...)
			f.burstNote(t, p, 100, at(10, 9, 0), at(10, 9, 10))
			f.burstNote(t, p, 100, at(10, 15, 0), at(10, 15, 10))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			p := seed(t, f)
			c.burst(t, f, p)
			f.insert(t, morning(p, 25, 14)...)
			f.checkNoMilestone(t, milestonePass(t, f.milestonesOn(), bestNow), p)
		})
	}

	// 4 of the 80 came on Mar 13, which had 100 other visitors. Leaving all 80 out
	// of both days leaves 24 on Mar 13 and 36 on Mar 14.
	t.Run("over the midnight between a best day and the next", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 12)...)
		f.insert(t, morning(p, 100, 13)...)
		f.burst(t, p, 80, at(13, 23, 59), 20*time.Minute)
		milestonePass(t, svc, at(14, 1, 5)) // counts to midnight
		f.insert(t, morning(p, 40, 14)...)
		milestonePass(t, svc, bestNow)
		n := f.oneMilestone(t, p)
		if want := "Best day yet: 24 visitors on Mar 13, past 10 on Mar 12, not counting likely automated ones."; n.text != want {
			t.Errorf("text = %q, want %q", n.text, want)
		}
	})
}

// One setup's burst comes in two waves, with a quieter stretch between them
// that the burst pass counts only once the second wave comes. Both passes run
// every 5 minutes, the burst pass first.
func TestBestDayWaitsForABurstsSecondWave(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, everyDay(p, "day", 10, -18, 14)...)
	f.insert(t, visits(p, "first", 60, at(14, 9, 50), 30*time.Second, "")...)
	f.insert(t, visits(p, "one", 1, at(14, 10, 19), time.Second, "")...)
	f.insert(t, visits(p, "between", 45, at(14, 10, 21), 8*time.Minute, "")...)
	f.insert(t, visits(p, "second", 60, at(14, 11, 11), 30*time.Second, "")...)
	burstPass := bursts.NewService(f.ch.Conn, f.notes, bursts.Config{Enabled: true})
	svc := f.milestonesOn()
	for now := at(14, 9, 55); !now.After(at(14, 11, 40)); now = now.Add(5 * time.Minute) {
		if _, err := burstPass.Pass(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		f.checkNoMilestone(t, milestonePass(t, svc, now), p)
		if t.Failed() {
			t.Fatalf("after the pass at %s", now.Format("15:04"))
		}
	}
	got, err := f.notes.BurstVisitors(t.Context(), at(14, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	// everyDay's visitors have the same setup, so the note counts those who came
	// meanwhile too.
	if len(got[p]) != 1 || got[p][0].Count < 166 {
		t.Errorf("burst notes = %+v, want one that counts all 166 of the burst", got[p])
	}
}

// aiVisits gives n visitors on March d from 10:00 UTC, 20 minutes apart, each
// arriving from referrer and with source as their utm_source, either left out
// when empty.
func aiVisits(project, prefix string, n, d int, referrer, source string) []testutil.Event {
	events := visits(project, prefix, n, at(d, 10, 0), time.Duration(n)*20*time.Minute, referrer)
	if source != "" {
		events = tagged(events, attribution.PropUTMSource, source)
	}
	return events
}

// firstAINotes returns the project's first AI visit notes, oldest first.
func (f *fixture) firstAINotes(t *testing.T, project string) []storedMilestone {
	t.Helper()
	return slices.DeleteFunc(f.milestoneNotes(t, project), func(n storedMilestone) bool { return n.groupKey != firstAIKey })
}

// A visitor counts as an AI assistant's exactly when the channel taxonomy files
// their referrer and utm_source so, as ingest stores them.
func TestAIVisitsMatchTheChannelTaxonomy(t *testing.T) {
	f := newFixture(t)
	page := "https://shop.example.com/"
	for _, c := range []struct {
		name string
		in   attribution.Input
	}{
		{"an assistant's referrer", attribution.Input{URL: page, Referrer: "https://chatgpt.com/"}},
		{"its www host", attribution.Input{URL: page, Referrer: "https://www.perplexity.ai/search?q=dogs"}},
		{"its subdomain", attribution.Input{URL: page, Referrer: "https://labs.perplexity.ai/"}},
		{"a name it ends with", attribution.Input{URL: page, Referrer: "https://notperplexity.ai/"}},
		{"a search engine", attribution.Input{URL: page, Referrer: "https://www.google.com/"}},
		{"gemini, not google", attribution.Input{URL: page, Referrer: "https://gemini.google.com/app"}},
		{"its utm_source tag", attribution.Input{URL: page + "?utm_source=chatgpt.com"}},
		{"a bare name", attribution.Input{URL: page + "?utm_source=Perplexity"}},
		{"another bare name", attribution.Input{URL: page + "?utm_source=openai"}},
		{"a newsletter", attribution.Input{URL: page + "?utm_source=newsletter"}},
		{"a source's subdomain", attribution.Input{URL: page + "?utm_source=m.chatgpt.com"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			out := attribution.Derive(c.in)
			e := visits(p, "v", 1, at(14, 10, 0), time.Minute, out.ReferrerDomain)
			if out.UTMSource != "" {
				e = tagged(e, attribution.PropUTMSource, out.UTMSource)
			}
			f.insert(t, e...)
			got, err := reader{ch: f.ch.Conn}.aiVisits(t.Context(), []string{p}, at(14, 0, 0), at(15, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if want := out.Channel == attribution.ChannelAIAssistants; (got[p].visitors == 1) != want {
				t.Errorf("channel %q, and the read counted %d visitors from AI assistants; want 1 just when the channel is %q",
					out.Channel, got[p].visitors, attribution.ChannelAIAssistants)
			}
		})
	}
}

func TestFirstAIVisit(t *testing.T) {
	// seed gives a project 32 days of other visitors, from Feb 10 to Mar 13.
	seed := func(t *testing.T, f *fixture) string {
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -18, 13)...)
		return p
	}
	check := func(t *testing.T, n storedMilestone, start, end time.Time, text string, visitors int64) {
		t.Helper()
		if !n.start.Equal(start) || !n.end.Equal(end) || n.text != text {
			t.Errorf("note spans [%s, %s) with %q; want [%s, %s) with %q", n.start.UTC(), n.end.UTC(), n.text, start, end, text)
		}
		if n.emoji != milestoneEmoji || n.category != commonannotationsv1.Category_CATEGORY_TRAFFIC.String() {
			t.Errorf("emoji %q and category %s, want a trophy and traffic", n.emoji, n.category)
		}
		if got := n.details.GetFirstAiVisit().GetVisitorCount(); got != visitors {
			t.Errorf("details = %v, want %d visitors", n.details, visitors)
		}
	}

	t.Run("a first visit from an assistant", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		res := milestonePass(t, f.milestonesOn(), bestNow)
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		// The two came at 10:00 and 10:20.
		check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitors from AI assistants: 2 on Mar 14.", 2)
		if res.Candidates != 1 || res.Written != 1 {
			t.Errorf("result = %+v, want 1 candidate and 1 note", res)
		}
	})

	t.Run("one visitor, by a utm_source tag", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 1, 14, "", "chatgpt.com")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitor from an AI assistant on Mar 14.", 1)
	})

	t.Run("one in the 28 days before", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, aiVisits(p, "before", 1, 4, "chatgpt.com", "")...)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		res := milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 || res.Candidates != 0 {
			t.Errorf("%d notes and result %+v; want none, and no candidate", len(got), res)
		}
	})

	t.Run("one long before", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, visits(p, "long", 1, at(14, 10, 0).AddDate(0, 0, -400), time.Minute, "perplexity.ai")...)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		res := milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 || res.Candidates != 1 {
			t.Errorf("%d notes and result %+v; want none, and 1 candidate", len(got), res)
		}
	})

	t.Run("events dated before the project's creation", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.created(t, p, at(-13, 12, 0)) // 27 of its 32 days with visitors come since
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 {
			t.Errorf("27 days with visitors since its creation: %d first AI visit notes, want none", len(got))
		}
	})

	// One visitor's clock is wrong. Two may be an import's, who came then.
	t.Run("a visit dated before the project existed", func(t *testing.T) {
		f := newFixture(t)
		one, two := seed(t, f), seed(t, f)
		for p, n := range map[string]int{one: 1, two: 2} {
			f.insert(t, visits(p, "clock", n, time.Date(2020, 1, 1, 0, 5, 0, 0, time.UTC), time.Minute, "chatgpt.com")...)
			f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		}
		milestonePass(t, f.milestonesOn(), bestNow)
		got := f.firstAINotes(t, one)
		if len(got) != 1 {
			t.Fatalf("one visitor before the project existed: %d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitors from AI assistants: 2 on Mar 14.", 2)
		if got := f.firstAINotes(t, two); len(got) != 0 {
			t.Errorf("two visitors before the project existed: %d first AI visit notes, want none", len(got))
		}
	})

	// Created at noon on Feb 14, it has page views on 28 days by Mar 14, and the 28
	// days that a candidate has no such visit in begin on the day it was created. A
	// view of 2020 comes before them.
	t.Run("a visit dated earlier on the day the project was created", func(t *testing.T) {
		f := newFixture(t)
		one, two := seed(t, f), seed(t, f)
		for p, older := range map[string]string{one: "clock", two: "another"} {
			f.created(t, p, at(-14, 12, 0))
			f.insert(t, visits(p, "clock", 1, at(-14, 8, 0), time.Minute, "chatgpt.com")...)
			f.insert(t, visits(p, older, 1, time.Date(2020, 1, 1, 0, 5, 0, 0, time.UTC), time.Minute, "chatgpt.com")...)
			f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		}
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, one); len(got) != 1 {
			t.Errorf("one visitor before the project existed: %d first AI visit notes, want 1", len(got))
		} else {
			check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitors from AI assistants: 2 on Mar 14.", 2)
		}
		if got := f.firstAINotes(t, two); len(got) != 0 {
			t.Errorf("two visitors before the project existed: %d first AI visit notes, want none", len(got))
		}
	})

	// Its visitors from AI assistants came before too, unseen: pug has none of its
	// page views from before that day.
	t.Run("web tracking added to an older project", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, serverEvents(p, 10, -18, 13)...)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 {
			t.Errorf("%d notes, want none on its first day of page views: %s", len(got), got[0].text)
		}
	})

	t.Run("a new project", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -13, 13)...) // 27 days
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 {
			t.Errorf("%d notes, want none for a project with 27 days of visitors", len(got))
		}
	})

	// On that day the project had 27 days of visitors.
	t.Run("one the day before in a new project", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, everyDay(p, "day", 10, -14, 13)...) // 28 days
		f.insert(t, aiVisits(p, "before", 1, 13, "chatgpt.com", "")...)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 {
			t.Errorf("%d notes, want none: %s", len(got), got[0].text)
		}
	})

	t.Run("a bot's", func(t *testing.T) {
		f := newFixture(t)
		p := seed(t, f)
		f.insert(t, tagged(aiVisits(p, "ai", 2, 14, "chatgpt.com", ""), autoprop.PropBot, "true")...)
		milestonePass(t, f.milestonesOn(), bestNow)
		if got := f.firstAINotes(t, p); len(got) != 0 {
			t.Errorf("%d notes, want none for a bot's visits", len(got))
		}
	})

	t.Run("the day goes on", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 1, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, at(14, 12, 0))
		f.insert(t, visits(p, "later", 2, at(14, 15, 0), time.Hour, "perplexity.ai")...)
		res := milestonePass(t, svc, at(14, 16, 30))
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 10, 0), at(14, 16, 0), "First visitors from AI assistants: 3 on Mar 14.", 3)
		if res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want the note extended", res)
		}
	})

	// The next day's passes judge the day once more, up to its end, and that
	// day's own visitors aren't the first.
	t.Run("after its day's last pass", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		if res := milestonePass(t, svc, at(14, 23, 55)); res.Candidates != 0 {
			t.Errorf("before the visit: result = %+v, want no candidate", res)
		}
		f.insert(t, visits(p, "ai", 1, at(14, 23, 56), time.Minute, "chatgpt.com")...)
		f.insert(t, visits(p, "next", 2, at(15, 0, 1), time.Minute, "chatgpt.com")...)
		milestonePass(t, svc, at(15, 0, 5))
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 23, 30), at(15, 0, 0), "First visitor from an AI assistant on Mar 14.", 1)
	})

	t.Run("its day's last visitors", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 1, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, at(14, 23, 55))
		f.insert(t, visits(p, "last", 1, at(14, 23, 56), time.Minute, "chatgpt.com")...)
		if res := milestonePass(t, svc, at(15, 0, 5)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("the next day's first pass: result = %+v, want the note extended", res)
		}
		if res := milestonePass(t, svc, at(15, 0, 10)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 10, 0), at(15, 0, 0), "First visitors from AI assistants: 2 on Mar 14.", 2)
	})

	t.Run("a visit earlier that day that comes late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, bestNow)
		f.insert(t, visits(p, "late", 1, at(14, 8, 10), time.Minute, "chatgpt.com")...)
		milestonePass(t, svc, bestNow.Add(5*time.Minute))
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 8, 0), at(14, 10, 30), "First visitors from AI assistants: 3 on Mar 14.", 3)
	})

	// Such as from an app that was offline. The note keeps its day.
	t.Run("a visit of the day before that comes late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, bestNow)
		f.insert(t, visits(p, "late", 1, at(13, 22, 0), time.Minute, "chatgpt.com")...)
		milestonePass(t, svc, bestNow.Add(5*time.Minute))
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes, want 1", len(got))
		}
		check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitors from AI assistants: 2 on Mar 14.", 2)
	})

	t.Run("in a half hour's first minute", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, visits(p, "ai", 2, at(14, 12, 0), 15*time.Second, "chatgpt.com")...)
		if res := milestonePass(t, svc, at(14, 12, 0).Add(20*time.Second)); res.Candidates != 1 || res.Written != 0 || res.Skipped != 1 {
			t.Errorf("a pass 20 s into the half hour = %+v, want 1 candidate, skipped", res)
		}
		milestonePass(t, svc, at(14, 12, 5))
		got := f.firstAINotes(t, p)
		if len(got) != 1 {
			t.Fatalf("%d first AI visit notes after the next pass, want 1", len(got))
		}
		check(t, got[0], at(14, 12, 0), at(14, 12, 5), "First visitors from AI assistants: 2 on Mar 14.", 2)
	})

	t.Run("a pass with nothing new", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, bestNow)
		res := milestonePass(t, svc, bestNow.Add(5*time.Minute))
		if got := f.firstAINotes(t, p); len(got) != 1 || res.Written != 0 || res.Extended != 0 {
			t.Errorf("%d notes and result %+v, want the one note untouched", len(got), res)
		}
	})

	t.Run("never again", func(t *testing.T) {
		f := newFixture(t)
		svc := f.milestonesOn()
		p := seed(t, f)
		f.insert(t, aiVisits(p, "ai", 2, 14, "chatgpt.com", "")...)
		milestonePass(t, svc, bestNow)
		f.insert(t, aiVisits(p, "next", 3, 15, "chatgpt.com", "")...)
		res := milestonePass(t, svc, at(15, 18, 0))
		got := f.firstAINotes(t, p)
		if len(got) != 1 || res.Written != 0 || res.Extended != 0 {
			t.Fatalf("%d notes and result %+v, want the one note untouched", len(got), res)
		}
		check(t, got[0], at(14, 10, 0), at(14, 10, 30), "First visitors from AI assistants: 2 on Mar 14.", 2)
	})
}
