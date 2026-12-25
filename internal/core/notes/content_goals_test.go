package notes

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// anyOf is the event of a goal that visitors reach with any event of kind.
func anyOf(kind string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
}

// oneContent returns the project's only content launch note, and fails unless it has one.
func (f *fixture) oneContent(t *testing.T, project string) storedContent {
	t.Helper()
	got := f.contentNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d content launch notes, want 1", len(got))
	}
	return got[0]
}

// reachedBy is how visitors of new content reached g, with pending more who still can.
func reachedBy(g goals.Goal, visitors, pending int64) *annotationsv1.GoalOutcome {
	return annotationsv1.GoalOutcome_builder{
		GoalId: proto.String(g.ID), GoalEtag: proto.String(g.Etag()), DisplayName: proto.String(g.DisplayName),
		VisitorCount: proto.Int64(visitors), PendingVisitorCount: proto.Int64(pending),
	}.Build()
}

// notReached is g when nobody who opened new content was seen to reach it.
func notReached(g goals.Goal) *annotationsv1.GoalOutcome {
	return annotationsv1.GoalOutcome_builder{
		GoalId: proto.String(g.ID), GoalEtag: proto.String(g.Etag()), DisplayName: proto.String(g.DisplayName),
	}.Build()
}

// plays is visitor's content_played of the new content.
func plays(project, visitor string, when time.Time) testutil.Event {
	e := opens(project, "", 1, when, lights)[0]
	e.DistinctID, e.Kind = visitor, "content_played"
	return e
}

// A visitor has a day to reach a goal from the first time they open the content on its busiest day, and opening it can
// reach a goal itself.
func TestContentLaunchGoals(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	opened, played, shared := f.goal(t, p, "Opened it", anyOf("content_opened")), f.goal(t, p, "Played it", anyOf("content_played")),
		f.goal(t, p, "Shared it", anyOf("content_shared"))
	launch := opens(p, "reader", 20, at(14, 10, 0), lights)
	play := func(visitor string, when time.Time) testutil.Event { return plays(p, visitor, when) }
	f.insert(t, slices.Concat(appDays(p, 40, -7, 16, "content_id"), launch)...)
	for _, e := range launch[:9] {
		f.insert(t, play(e.DistinctID, e.OccurTime.Add(5*time.Minute)), play(e.DistinctID, e.OccurTime.Add(10*time.Minute)))
	}

	svc := f.contentOn()
	check := func(now time.Time, writes int, end time.Time, headline string, reached []*annotationsv1.GoalOutcome, said string) {
		t.Helper()
		if res := contentPass(t, svc, now); res.Written+res.Extended != writes {
			t.Errorf("at %s: result = %+v, want %d writes", now, res, writes)
		}
		n := f.oneContent(t, p)
		if want := "New content harbour-lights drew " + headline + " " + said; n.text != want || !n.end.Equal(end) {
			t.Errorf("at %s: %q until %s, want %q until %s", now, n.text, n.end.UTC(), want, end)
		}
		if !slices.EqualFunc(n.details.GetGoals(), reached, func(a, b *annotationsv1.GoalOutcome) bool { return proto.Equal(a, b) }) {
			t.Errorf("at %s: goals = %v, want %v", now, n.details.GetGoals(), reached)
		}
	}
	const first = "20 visitors on Mar 14, 50% of the app's that day."
	soFar := []*annotationsv1.GoalOutcome{reachedBy(opened, 20, 0), reachedBy(played, 9, 11), notReached(shared)}
	check(at(14, 23, 0), 1, at(14, 12, 0), first, soFar, "Opened it: 20 of them (100%) within a day. Played it: 9 of them (45%) so far.")
	// After midnight a pass counts the other new ones, none here. Later two of the eleven are out of time, which is no news.
	check(at(15, 0, 5), 1, at(14, 12, 0), first, soFar, "Opened it: 20 of them (100%) within a day. Played it: 9 of them (45%) so far.")
	check(at(15, 9, 0), 0, at(14, 12, 0), first, soFar, "Opened it: 20 of them (100%) within a day. Played it: 9 of them (45%) so far.")

	// One signs in and plays it under the new id, 23 hours after opening it. Another does a whole day after. The day's last
	// pass has news of both days, since enough visitors open it on the second.
	f.identify(t, p, launch[9].DistinctID, "signed-in")
	f.insert(t, play("signed-in", launch[9].OccurTime.Add(23*time.Hour)), play(launch[10].DistinctID, launch[10].OccurTime.Add(24*time.Hour)))
	f.insert(t, opens(p, "reader", 16, at(15, 14, 0), lights)...)
	check(at(15, 23, 50), 2, at(15, 16, 0), first, []*annotationsv1.GoalOutcome{reachedBy(opened, 20, 0), reachedBy(played, 10, 0), notReached(shared)},
		"Opened it: 20 of them (100%) within a day. Played it: 10 of them (50%).")

	// A busier day has its own visitors, and what those did.
	busiest := opens(p, "reader", 30, at(16, 10, 0), lights)
	f.insert(t, busiest...)
	for _, e := range busiest[:3] {
		f.insert(t, play(e.DistinctID, e.OccurTime.Add(5*time.Minute)))
	}
	check(at(16, 23, 0), 1, at(16, 12, 0), "30 visitors on Mar 16, 75% of the app's that day. First opened on Mar 14.",
		[]*annotationsv1.GoalOutcome{reachedBy(opened, 30, 0), reachedBy(played, 3, 27), notReached(shared)},
		"Opened it: 30 of them (100%) within a day. Played it: 3 of them (10%) so far.")
}

// The 24 hours of a day's last visitors end after the next day's last pass, and up to an hour later still when clocks go
// forward on that day.
func TestContentLaunchGoalsOfTheLastVisitors(t *testing.T) {
	for _, tc := range []struct {
		name, zone string
		end        time.Time // of the busiest day
	}{
		{"before a day of 24 hours", "", at(15, 0, 0)},
		{"before one of 23", "America/New_York", at(8, 5, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, tc.zone)
			played := f.goal(t, p, "Played it", anyOf("content_played"))
			launch := opens(p, "reader", 20, tc.end.Add(-2*time.Hour), lights) // the last of them 6 minutes before the end
			play := func(i int, after time.Duration) {
				t.Helper()
				f.insert(t, plays(p, launch[i].DistinctID, launch[i].OccurTime.Add(after)))
			}
			f.insert(t, slices.Concat(appDays(p, 40, -14, 16, "content_id"), launch)...)
			for i := range 9 {
				play(i, 5*time.Minute)
			}
			svc := f.contentOn()
			check := func(what string, pass func(*testing.T, *Service, time.Time) Result, after time.Duration, visitors, pending int64) {
				t.Helper()
				pass(t, svc, tc.end.Add(after))
				if got, want := f.oneContent(t, p).details.GetGoals(), reachedBy(played, visitors, pending); len(got) != 1 || !proto.Equal(got[0], want) {
					t.Errorf("%s: goals = %v, want %v", what, got, want)
				}
			}
			check("on the day", contentPass, -time.Minute, 9, 11)
			check("ten minutes before a day has passed", contentPass, 24*time.Hour-10*time.Minute, 9, 0)
			play(19, 24*time.Hour-time.Minute)
			check("a day after it, without the goals", f.contentPassWithoutGoals, 24*time.Hour+time.Minute, 9, 0)
			check("with them", contentPass, 24*time.Hour+5*time.Minute, 10, 0)
			play(18, 23*time.Hour) // from a phone that was offline
			check("ten minutes after it", contentPass, 24*time.Hour+10*time.Minute, 10, 0)
		})
	}
}

// Somebody who reaches a goal without opening the new content in the app isn't one of its visitors.
func TestContentLaunchGoalsCountOnlyWhoOpenedIt(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	played := f.goal(t, p, "Played it", anyOf("content_played"))
	f.insert(t, slices.Concat(appDays(p, 40, -7, 14, "content_id"), opens(p, "reader", 15, at(14, 10, 0), lights),
		ofKind("content_played", opens(p, "listener", 10, at(14, 11, 0), byID("content_id", "old"))), // something else, in the app
		ofKind("content_played", tagged(opens(p, "guest", 10, at(14, 12, 0), lights), autoprop.PropPlatform, "web")))...)
	contentPass(t, f.contentOn(), at(14, 23, 0))
	n := f.oneContent(t, p)
	if want := "New content harbour-lights drew 15 visitors on Mar 14, 30% of the app's that day."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	if want := notReached(played); len(n.details.GetGoals()) != 1 || !proto.Equal(n.details.GetGoals()[0], want) {
		t.Errorf("goals = %v, want %v", n.details.GetGoals(), want)
	}
}

// How many other new pieces drew enough to be named is known once the day is over, and counted once.
func TestContentLaunchOthers(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	on := func(d, n int, id string) []testutil.Event {
		return opens(p, "reader", n, at(d, 10, 0), byID("content_id", id))
	}
	f.insert(t, slices.Concat(appDays(p, 40, -7, 17, "content_id"), on(14, 20, "harbour-lights"), on(14, 15, "salt-road"),
		on(14, 16, "tin-whistle"), on(14, 14, "too-few"), on(14, 15, "https://example.com/films/1"))...) // a note can't print the last
	svc := f.contentOn()
	check := func(now time.Time, others int64, want string) { // 0 others: not counted yet
		t.Helper()
		contentPass(t, svc, now)
		n := f.oneContent(t, p)
		if n.text != want {
			t.Errorf("at %s: text = %q, want %q", now, n.text, want)
		}
		if d := n.details; d.GetPeakDayOtherLaunchCount() != others || d.HasPeakDayOtherLaunchCount() != (others > 0) {
			t.Errorf("at %s: details = %v, want %d others", now, d, others)
		}
	}
	const first = "New content harbour-lights drew 20 visitors on Mar 14, 50% of the app's that day."
	check(at(14, 23, 55), 0, first)
	check(at(15, 0, 5), 3, first+" 3 other new ones drew 15 visitors or more.")
	f.insert(t, on(14, 15, "late")...)
	check(at(15, 0, 10), 3, first+" 3 other new ones drew 15 visitors or more.")

	// A busier day has its own.
	f.insert(t, slices.Concat(on(15, 30, "harbour-lights"), on(15, 15, "https://example.com/films/2"))...)
	const second = "New content harbour-lights drew 30 visitors on Mar 15, 75% of the app's that day. First opened on Mar 14."
	check(at(15, 23, 55), 0, second)
	check(at(16, 0, 5), 1, second+" 1 other new one drew 15 visitors or more.")
}

// A note is worth having without its goals. One that has them doesn't lose them when a later read of them fails, be it on
// the same day or on a busier one.
func TestContentLaunchFailedGoals(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.goal(t, p, "Opened it", anyOf("content_opened"))
	f.insert(t, slices.Concat(appDays(p, 40, -7, 15, "content_id"), opens(p, "reader", 15, at(14, 10, 0), lights))...)
	svc := f.contentOn()
	const (
		fifteen = "New content harbour-lights drew 15 visitors on Mar 14, 38% of the app's that day."
		reached = " Opened it: 15 of them (100%) within a day."
		twenty  = "New content harbour-lights drew 20 visitors on Mar 14, 50% of the app's that day. Opened it: 20 of them (100%) within a day."
	)
	for _, step := range []struct {
		name  string
		pass  func(*testing.T, *Service, time.Time) Result
		opens int // visitors who open it on the pass's day, before it
		at    time.Time
		want  string
	}{
		{"a new note", f.contentPassWithoutGoals, 0, at(14, 20, 0), fifteen},
		{"the read works again", contentPass, 0, at(14, 20, 5), fifteen + reached},
		{"more visitors, and it fails", f.contentPassWithoutGoals, 20, at(14, 20, 10), fifteen + reached},
		{"it works again", contentPass, 0, at(14, 20, 15), twenty},
		{"a busier day, and it fails", f.contentPassWithoutGoals, 30, at(15, 20, 0), twenty},
		{"it works again on that day", contentPass, 0, at(15, 20, 5),
			"New content harbour-lights drew 30 visitors on Mar 15, 75% of the app's that day. First opened on Mar 14. Opened it: 30 of them (100%) within a day."},
	} {
		if step.opens > 0 {
			f.insert(t, opens(p, "reader", step.opens, at(step.at.Day(), 13, 0), lights)...)
		}
		step.pass(t, svc, step.at)
		if n := f.oneContent(t, p); n.text != step.want {
			t.Errorf("%s: text = %q, want %q", step.name, n.text, step.want)
		}
	}
}

// A pass reads the app's visitors before the content's, so somebody can come in between.
func TestContentLaunchShareIsAtMostAll(t *testing.T) {
	f := newFixture(t)
	p := Project{ID: f.project(t, ""), Loc: time.UTC}
	d := contentDay{start: at(14, 0, 0), until: at(14, 23, 0), app: 15, usual: 40}
	o := opened{property: "content_id", id: "harbour-lights", visitors: 16, first: at(14, 10, 0), last: at(14, 12, 0)}
	got, err := f.contentOn().contentDetails(t.Context(), reader{ch: f.ch.Conn, now: d.until}, p, d, o, o.first, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetPeakDayVisitorCount() != 16 || got.GetPeakDayAppVisitorCount() != 16 {
		t.Errorf("%d of the app's %d visitors, want 16 of 16", got.GetPeakDayVisitorCount(), got.GetPeakDayAppVisitorCount())
	}
}

// Somebody's data was erased since the last pass, so one visitor fewer can still reach a goal.
func TestContentLaunchGoalsOfFewerVisitors(t *testing.T) {
	f := newFixture(t)
	p := Project{ID: f.project(t, ""), Loc: time.UTC}
	played := f.goal(t, p.ID, "Played it", anyOf("content_played"))
	launch := opens(p.ID, "reader", 19, at(14, 10, 0), lights)
	f.insert(t, launch...)
	for _, e := range launch[:9] {
		f.insert(t, plays(p.ID, e.DistinctID, e.OccurTime.Add(5*time.Minute)))
	}
	d := contentDay{start: at(14, 0, 0), until: at(14, 23, 0), app: 40, usual: 40}
	o := opened{property: "content_id", id: "harbour-lights", visitors: 19, first: at(14, 10, 0), last: at(14, 12, 0)}
	stored := annotationsv1.ContentLaunchDetails_builder{
		PeakDayStartTime: timestamppb.New(d.start), PeakDayVisitorCount: proto.Int64(20), Goals: []*annotationsv1.GoalOutcome{reachedBy(played, 9, 11)},
	}.Build()
	got, err := f.contentOn().contentDetails(t.Context(), reader{ch: f.ch.Conn, now: d.until}, p, d, o, o.first, stored)
	if err != nil {
		t.Fatal(err)
	}
	if want := reachedBy(played, 9, 10); len(got.GetGoals()) != 1 || !proto.Equal(got.GetGoals()[0], want) {
		t.Errorf("goals = %v, want %v", got.GetGoals(), want)
	}
}

func TestGoalsReached(t *testing.T) {
	gs := []goals.Goal{{ID: "g1", DisplayName: "Played it"}, {ID: "g2", DisplayName: "Shared it"}, {ID: "g3", DisplayName: "Opened it"}}
	// Someone opened the content after the day's visitors were counted, so 21 of 20 reached the last goal or still can.
	got := goalsReached(gs, stepCounts{visitors: 21, did: []int64{9, 0, 21}, pending: []int64{12, 21, 0}}, 20)
	want := []*annotationsv1.GoalOutcome{reachedBy(gs[0], 9, 11), notReached(gs[1]), reachedBy(gs[2], 20, 0)}
	if !slices.EqualFunc(got, want, func(a, b *annotationsv1.GoalOutcome) bool { return proto.Equal(a, b) }) {
		t.Errorf("goalsReached = %v, want %v", got, want)
	}
}
