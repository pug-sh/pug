package ideas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/core/insights"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// pressed is when the tries of the tests without a database begin.
var pressed = at(100, 12, 0)

// showing is the night so many days after a try began, when those who came since have this verdict. Of 100 a day so many did it, and
// ten before.
func showing(nights int, v ideasv1.Verdict, did float64) night {
	days, sources := turnouts(daily("Direct", 28, 100, 10), daily("Direct", 7, 100, did))
	return night{
		start: pressed, now: at(100+nights, 3, 30), from: at(72, 0, 0), until: at(100+nights, 0, 0), seen: at(100+nights, 0, 0),
		days: days, sources: sources, people: total(days).since.did,
		says: finding{verdict: v, comparison: ideasv1.Comparison_builder{DidCount: proto.Int64(40)}.Build()},
	}
}

// said is a try after that night. more is whether clearly more people do it than before.
func said(was followed, nights int, v ideasv1.Verdict, more bool) followed {
	did := 10.0
	if more {
		did = 15
	}
	return showing(nights, v, did).after(was)
}

// It works as soon as pug can say so. Everything else that ends a try has to be so for two weeks.
func TestHowATryEnds(t *testing.T) {
	const (
		holdsUp    = ideasv1.Verdict_VERDICT_HOLDS_UP
		noUse      = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
		onlyKeen   = ideasv1.Verdict_VERDICT_ONLY_KEEN
		otherWay   = ideasv1.Verdict_VERDICT_OTHER_WAY
		torn       = ideasv1.Verdict_VERDICT_CANNOT_TELL
		everybody  = ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY
		inTwoParts = ideasv1.Verdict_VERDICT_NOT_THROUGHOUT
		tooFew     = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
		missed     = ideasv1.Verdict_VERDICT_UNSPECIFIED // pug didn't look

		open       = ideasv1.TryResult_TRY_RESULT_UNSPECIFIED
		works      = ideasv1.TryResult_TRY_RESULT_WORKS
		didNotHelp = ideasv1.TryResult_TRY_RESULT_DID_NOT_HELP
		cannotTell = ideasv1.TryResult_TRY_RESULT_CANNOT_TELL
	)
	nights := func(n int, v ideasv1.Verdict) []ideasv1.Verdict { return slices.Repeat([]ideasv1.Verdict{v}, n) }
	for _, c := range []struct {
		name   string
		nights []ideasv1.Verdict // from the 8th after it began on
		more   bool
		want   ideasv1.TryResult
		sure   int // until which of these nights pug says when it will be sure, 0 for never
	}{
		{"more do it, and it holds up", nights(1, holdsUp), true, works, 0},
		{"it holds up, and no more do it", nights(30, holdsUp), false, open, 0},
		{"more do it, and pug can't say yet", nights(30, tooFew), true, open, 0},
		{"more do it, and it holds up only now and then", nights(30, inTwoParts), true, open, 0},
		{"no difference for two weeks", nights(14, noUse), true, didNotHelp, 14},
		{"no difference for a night less", nights(13, noUse), true, open, 14},
		{"no use, each night in another way", slices.Concat(nights(5, noUse), nights(5, onlyKeen), nights(4, otherWay)), true, didNotHelp, 14},
		{"no use, while no more do it", nights(14, onlyKeen), false, didNotHelp, 14},
		{"no use but for a night", slices.Concat(nights(10, noUse), nights(1, tooFew), nights(13, noUse)), true, open, 25},
		{"no use, and three nights without a look", slices.Concat(nights(5, noUse), nights(3, missed), nights(9, noUse)), true, didNotHelp, 17},
		{"the same for a night less", slices.Concat(nights(5, noUse), nights(3, missed), nights(8, noUse)), true, open, 17},
		{"no use on two nights two weeks apart", slices.Concat(nights(1, noUse), nights(13, missed), nights(1, noUse)), true, open, 27},
		{"no use but for a night, and then for two weeks", slices.Concat(nights(10, noUse), nights(1, holdsUp), nights(14, noUse)), false, didNotHelp, 25},
		{"the comparisons contradict each other for two weeks", nights(14, torn), true, cannotTell, 14},
		{"nobody is left to compare with for two weeks", nights(14, everybody), true, cannotTell, 14},
		{"a contradiction that becomes a no", append(nights(13, torn), noUse), true, didNotHelp, 14},
		{"it holds up after all", append(nights(13, noUse), holdsUp), true, works, 0},
	} {
		var try followed
		for i, v := range c.nights {
			if try.HasResult() {
				t.Errorf("%s: it ended on night %d of %d", c.name, i, len(c.nights))
			}
			if v == missed {
				continue
			}
			try = said(try, 8+i, v, c.more)
			if try.GetVerdict() != v || try.GetMoreDoIt() != c.more || try.GetComparison().GetDidCount() != 40 {
				t.Fatalf("%s: on night %d pug says %v", c.name, i+1, try)
			}
		}
		if try.GetResult() != c.want || try.HasResult() != (c.want != open) {
			t.Errorf("%s: the result is %v, want %v", c.name, try.GetResult(), c.want)
		}
		var sure time.Time // no day once it is
		if c.sure > len(c.nights) {
			sure = at(100+7+c.sure, 0, 0)
		}
		if got := try.GetComparison().GetExpectedTime(); try.GetComparison().HasExpectedTime() != !sure.IsZero() || !sure.IsZero() && !got.AsTime().Equal(sure) {
			t.Errorf("%s: pug will be sure at %v, want %v", c.name, got.AsTime(), sure)
		}
	}
}

// The day on which an answer was likely isn't the one on which pug is sure.
func TestTwoWeeksBeginWithTheFirstNo(t *testing.T) {
	guess := ideasv1.Try_builder{
		Verdict:    ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(),
		Comparison: ideasv1.Comparison_builder{NeededCount: proto.Int64(50), ExpectedTime: timestamppb.New(at(109, 0, 0))}.Build(),
	}.Build()
	try := said(followed{Try: guess}, 9, ideasv1.Verdict_VERDICT_NO_DIFFERENCE, true)
	if got, want := try.GetComparison().GetExpectedTime().AsTime(), at(122, 0, 0); try.HasResult() || !got.Equal(want) || try.GetComparison().HasNeededCount() {
		t.Errorf("after the first no the try is %v, want that pug is sure at %v", try, want)
	}
}

// Nobody is kept waiting for more than a year.
func TestATryEndsAfterAYear(t *testing.T) {
	const tooFew = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
	was := followed{Try: ideasv1.Try_builder{Comparison: ideasv1.Comparison_builder{NeededCount: proto.Int64(200)}.Build()}.Build()}
	for _, c := range []struct {
		night   int
		verdict ideasv1.Verdict
		want    ideasv1.TryResult
		needed  int64
	}{
		{365, tooFew, ideasv1.TryResult_TRY_RESULT_UNSPECIFIED, 200}, // it began at noon
		{366, tooFew, ideasv1.TryResult_TRY_RESULT_CANNOT_TELL, 0},
		{366, ideasv1.Verdict_VERDICT_NO_DIFFERENCE, ideasv1.TryResult_TRY_RESULT_CANNOT_TELL, 0}, // for a night only
		{366, ideasv1.Verdict_VERDICT_HOLDS_UP, ideasv1.TryResult_TRY_RESULT_WORKS, 0},
	} {
		try := said(was, c.night, c.verdict, true)
		if try.GetResult() != c.want || try.GetComparison().GetNeededCount() != c.needed || try.GetComparison().HasExpectedTime() {
			t.Errorf("%v on night %d: %v, want the result %v, %d needed and no day", c.verdict, c.night, try, c.want, c.needed)
		}
	}
	silent := followed{Try: &ideasv1.Try{}} // a newer version could have stored it so
	if silent.giveUp(); silent.GetResult() != ideasv1.TryResult_TRY_RESULT_CANNOT_TELL {
		t.Errorf("one that says nothing is %v, want that pug can't tell", silent)
	}
}

// Within the first week pug doesn't say that more people do it: a day says little, and some days of the week are unlike others.
func TestMoreDoItAfterAWeek(t *testing.T) {
	for night, want := range map[int]bool{7: false, 8: true} { // it began at noon
		if try := said(followed{}, night, ideasv1.Verdict_VERDICT_HOLDS_UP, true); try.GetMoreDoIt() != want || try.HasResult() != want {
			t.Errorf("on night %d pug says %v, want more_do_it = %t and a result = %t", night, try, want, want)
		}
	}
	// The numbers are there at once.
	try := said(followed{}, 1, ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, true)
	before, since := ideasv1.TryCount_builder{ArrivalCount: proto.Int64(2800), DidCount: proto.Int64(280)}.Build(),
		ideasv1.TryCount_builder{ArrivalCount: proto.Int64(700), DidCount: proto.Int64(105)}.Build()
	if !proto.Equal(try.GetBefore(), before) || !proto.Equal(try.GetSince(), since) {
		t.Errorf("who came is %v and %v, want %v and %v", try.GetBefore(), try.GetSince(), before, since)
	}
}

// Once more people do it, that stays so until no more of them do than before, or it would come and go with a few people.
func TestMoreDoItUntilTheyDoNot(t *testing.T) {
	const tooFew = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
	yes, no := said(followed{}, 8, tooFew, true), said(followed{}, 8, tooFew, false)
	for _, c := range []struct {
		was  followed
		did  float64
		want bool
	}{{yes, 11, true}, {yes, 10, false}, {no, 11, false}} {
		if got := showing(9, tooFew, c.did).after(c.was).GetMoreDoIt(); got != c.want {
			t.Errorf("with %v of 100 after a night with more_do_it = %t pug says %t, want %t", c.did, c.was.GetMoreDoIt(), got, c.want)
		}
	}
}

// A server may delete events that are older than a year or less, and with them the weeks before a try that still runs. What they said
// stays then.
func TestATryOutlivesTheWeeksBefore(t *testing.T) {
	const tooFew = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
	for _, more := range []bool{true, false} {
		was := said(followed{}, 8, tooFew, more)
		later := showing(100, tooFew, 0)
		later.days, later.sources = turnouts(nil, daily("Direct", 99, 100, 15))
		later.people = total(later.days).since.did
		try := later.after(was)
		if !proto.Equal(try.GetBefore(), was.GetBefore()) || try.GetMoreDoIt() != more || try.GetSince().GetArrivalCount() != 9900 {
			t.Errorf("after %v it is %v, want the same before and more_do_it = %t", was, try, more)
		}
	}
}

// How many it takes for an answer, and when they will have done it.
func TestWhatATryTakes(t *testing.T) {
	// Half of everybody reached the outcome, and there are many of them. Then 130 have to do it for coming back until half of the
	// range, 1.37 standard errors, is narrower than an eighth, and 62 for a goal, where one comparison decides and not two.
	half := pace{came: side{5000, 5000}, rates: side{all, all}}
	// Ten came a day before it began, and four of them did it.
	begins := func(comesBack bool, came pace) night {
		days, sources := turnouts(daily("Direct", 28, 10, 4), nil)
		return night{
			start: pressed, now: pressed, comesBack: comesBack, from: at(72, 0, 0), until: at(100, 0, 0), days: days, sources: sources,
			says: finding{verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, pace: came, tries: 1}, seen: pressed,
		}
	}
	check := func(what string, try interface{ GetComparison() *ideasv1.Comparison }, needed int64, expected time.Time) {
		t.Helper()
		c := try.GetComparison()
		if c.GetNeededCount() != needed || c.HasNeededCount() != (needed > 0) || c.HasExpectedTime() != !expected.IsZero() ||
			!expected.IsZero() && !c.GetExpectedTime().AsTime().Equal(expected) {
			t.Errorf("%s: it takes %v people until %v, want %d until %v", what, c.GetNeededCount(), c.GetExpectedTime().AsTime(), needed, expected)
		}
	}
	back := followed{Try: begins(true, half).first()}
	check("coming back", back, 130, at(100, 12, 0).Add(130*day/4+14*day))
	check("a goal", begins(false, half).first(), 62, at(100, 12, 0).Add(62*day/4))
	check("when nearly nobody reached it", begins(true, pace{came: side{9, 9991}, rates: side{all, all}}).first(), 0, time.Time{})
	check("when nine of 100 reached it", begins(true, pace{came: side{9, 91}, rates: side{all, all}}).first(), 0, time.Time{})
	check("when nobody reached it", begins(true, pace{came: side{0, 5000}, rates: side{all, all}}).first(), 0, time.Time{})
	check("when nobody came", begins(true, pace{}).first(), 0, time.Time{})

	// 130 of these would take over a year, so there is no day.
	slow := begins(true, half)
	slow.days, slow.sources = turnouts(daily("Direct", 28, 10, 1, 0, 0), nil)
	check("when few do it", slow.first(), 130, time.Time{})
	nobody := begins(true, half)
	nobody.days, nobody.sources = nil, nil
	check("when nobody does it", nobody.first(), 130, time.Time{})

	// On later nights pug goes by who did it since, and by how fast people came who do. Of ten a day five do it now, which isn't
	// clearly more than four.
	later := func(did float64, enough bool, views ...cells) night {
		n := begins(true, half)
		n.now, n.until, n.seen = at(128, 3, 30), at(127, 0, 0), at(114, 0, 0)
		n.days, n.sources = turnouts(daily("Direct", 28, 10, 4), daily("Direct", 27, 10, 5))
		n.people = total(n.days).since.did
		n.says = finding{
			verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, did: did, enough: enough, views: views, pace: half, tries: 1,
			comparison: ideasv1.Comparison_builder{DidCount: proto.Int64(int64(did)), NeededCount: proto.Int64(480)}.Build(),
		}
		return n
	}
	in := func(people, perDay float64) time.Time {
		return at(114, 0, 0).Add(time.Duration(people/perDay*24*float64(time.Hour)) + 14*day)
	}
	const perDay = (28*4.0 + 27*5) / 55
	check("while too few did it", later(20, false).after(back), 130, in(110, perDay))
	// Of 80 who did it and as many others half reached it. Both have to become three times as many.
	alike := func(n float64) cells {
		each, whole := side{n, n}, side{1000 * all, 1000 * all}
		return cells{of: []cell{{did: each, others: each, squares: each, people: each, sure: enoughOthers}}, did: whole, others: whole}
	}
	check("once enough did it", later(80, true, alike(40)).after(back), 250, in(170, perDay))
	check("when an answer was likely by now", later(300, true, alike(150)).after(back), 480, in(180, perDay))
	// Another 110 take half a year at the pace of so long a try, and its year is over in three weeks.
	late := later(20, false)
	late.start = at(127, 0, 0).Add(-345 * day)
	late.from = late.start.Add(-beforeTry)
	check("when they come after the try's year", late.after(back), 130, time.Time{})
	// A night on which too few had reached the outcome to say anything doesn't keep pug from it later.
	check("once enough reached it", later(20, false).after(followed{}), 130, in(110, perDay))
	// Nine of ten do it now. The weeks before say nothing any more about how fast they come.
	works := later(20, false)
	works.days, works.sources = turnouts(daily("Direct", 28, 10, 4), daily("Direct", 27, 10, 9))
	works.people = total(works.days).since.did
	check("once more people do it", works.after(back), 130, in(110, 27*9/26.5))
	// Nor do weeks in which nobody came, or whose events were deleted.
	alone := later(20, false)
	alone.days, alone.sources = turnouts(nil, daily("Direct", 27, 10, 5))
	check("when nobody came before", alone.after(back), 130, in(110, 27*5/26.5))
}

// start begins a try of an idea at a time, on a page that shows what runs.
func (l *lab) start(t *testing.T, idea *ideasv1.Idea, at time.Time) *ideasv1.Idea {
	t.Helper()
	got, err := l.press(t, idea, l.shown(t, idea), at)
	if err != nil || len(got.GetTries()) == 0 {
		t.Fatalf("start a try of %v: %v, %v", idea, got, err)
	}
	return got
}

// press begins a try of an idea at a time, on a page that shows shown.
func (l *lab) press(t *testing.T, idea *ideasv1.Idea, shown string, at time.Time) (*ideasv1.Idea, error) {
	return l.StartTry(t.Context(), l.project, "", l.person, idea.GetId(), shown, at)
}

// shown is the try that the page shows for an idea's outcome with another idea, and empty when none runs.
func (l *lab) shown(t *testing.T, idea *ideasv1.Idea) string {
	t.Helper()
	ideas, err := l.List(t.Context(), l.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range ideas {
		if other.GetId() != idea.GetId() && proto.Equal(other.GetOutcome(), idea.GetOutcome()) && isTried(other) {
			return other.GetTries()[0].GetId()
		}
	}
	return ""
}

// stop ends a try of an idea at a time.
func (l *lab) stop(t *testing.T, idea *ideasv1.Idea, try string, at time.Time) *ideasv1.Idea {
	t.Helper()
	got, err := l.StopTry(t.Context(), l.project, idea.GetId(), try, at)
	if err != nil {
		t.Fatalf("stop a try of %v: %v", idea, err)
	}
	return got
}

// runs is when each try of an idea began and ended, the newest first.
func (l *lab) runs(t *testing.T, idea *ideasv1.Idea) []string {
	t.Helper()
	var out []string
	for _, try := range l.whole(t, idea).GetTries() {
		one := try.GetStartTime().AsTime().Format("2 15:04") + " until"
		if try.HasEndTime() {
			one += try.GetEndTime().AsTime().Format(" 2 15:04")
		}
		out = append(out, one)
	}
	return out
}

func (l *lab) wantRuns(t *testing.T, what string, idea *ideasv1.Idea, want ...string) {
	t.Helper()
	if got := l.runs(t, idea); !slices.Equal(got, want) {
		t.Errorf("%s: it was tried from %q, want %q", what, got, want)
	}
}

// The page has all it needs from the press on: what the weeks before were like, how many it takes and when that will be.
func TestStartingATry(t *testing.T) {
	l := invited(t)
	signsUp, back := l.create(t, does("invite_sent"), reaches(does("signup"))), l.create(t, does("invite_sent"), comesBack())
	for _, c := range []struct {
		name        string
		idea        *ideasv1.Idea
		came, did   int64 // in the four weeks before
		least, most int64 // needed
		when        func(needed int64) time.Time
	}{
		// Three came a day, and one of them invited a friend. 9 in 10 of those sign up, and 1 in 5 of the others.
		{"signing up", signsUp, 84, 28, 240, 280, func(needed int64) time.Time { return lastNight.Add(time.Duration(needed) * day) }},
		// Yesterday's people are still in their first day. So many take more than a year.
		{"coming back", back, 81, 27, 480, 560, func(int64) time.Time { return time.Time{} }},
	} {
		got := l.start(t, c.idea, lastNight)
		if len(got.GetTries()) != 1 || !proto.Equal(got, l.whole(t, c.idea)) {
			t.Fatalf("%s: StartTry = %v, want the idea with one try, as it is read", c.name, got)
		}
		try := got.GetTries()[0]
		needed, when := try.GetComparison().GetNeededCount(), time.Time{}
		if needed < c.least || needed > c.most {
			t.Errorf("%s: it takes %d people, want %d to %d", c.name, needed, c.least, c.most)
		}
		if when = c.when(needed); try.GetComparison().HasExpectedTime() != !when.IsZero() || !when.IsZero() && !try.GetComparison().GetExpectedTime().AsTime().Equal(when) {
			t.Errorf("%s: pug can say around %v, want %v", c.name, try.GetComparison().GetExpectedTime().AsTime(), when)
		}
		try.GetComparison().ClearNeededCount()
		try.GetComparison().ClearExpectedTime()
		if n := l.count(t, "select count(*) from idea_tries where id = $1 and idea_id = $2", try.GetId(), c.idea.GetId()); n != 1 {
			t.Errorf("%s: the try has the id %q, want the one it is stored with", c.name, try.GetId())
		}
		want := ideasv1.Try_builder{
			Id: new(try.GetId()), StartTime: try.GetStartTime(), MoreDoIt: proto.Bool(false), Verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(),
			Before:     ideasv1.TryCount_builder{ArrivalCount: &c.came, DidCount: &c.did}.Build(),
			Since:      ideasv1.TryCount_builder{ArrivalCount: proto.Int64(0), DidCount: proto.Int64(0)}.Build(),
			Comparison: ideasv1.Comparison_builder{DidCount: proto.Int64(0)}.Build(),
		}.Build()
		if !proto.Equal(try, want) || !try.GetStartTime().AsTime().Equal(lastNight) {
			t.Errorf("%s: the try is %v, want %v from %v on", c.name, try, want, lastNight)
		}
	}
	listed, err := l.List(t.Context(), l.project)
	if err != nil || len(listed) != 2 || len(listed[0].GetTries()) != 1 || len(listed[1].GetTries()) != 1 {
		t.Errorf("List = %v, %v, want both with their try", listed, err)
	}
}

// Days are the project's own, here also the four weeks before.
func TestATryByTheProjectsDays(t *testing.T) {
	l := newLab(t, visitors("v", 33, at(279, 18, 0))...) // at 18:00, 2:00 and 10:00
	l.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", l.project)
	idea := l.create(t, does("invite_sent"), reaches(does("signup")))
	got, err := l.StartTry(t.Context(), l.project, "Asia/Kolkata", l.person, idea.GetId(), "", at(289, 18, 40)) // ten past midnight there
	if err != nil || len(got.GetTries()) != 1 {
		t.Fatalf("StartTry = %v, %v, want the idea with a try", got, err)
	}
	// Until 18:30, so with the one who came at 18:00 that day. Everything is new, so they begin with the second of the 11 who did it.
	for when, try := range map[string]*ideasv1.Try{"at once": got.GetTries()[0], "the next night": l.tonight(t, idea, at(290, 18, 40))} {
		if before := try.GetBefore(); before.GetArrivalCount() != 28 || before.GetDidCount() != 10 {
			t.Errorf("%s: before it began came %v, want 28, of whom 10 did it", when, before)
		}
	}
}

// For coming back, pug can't tell who is new in a project's first four weeks. Nobody counts then, before the press or since.
func TestATryInANewProject(t *testing.T) {
	for _, c := range []struct {
		name                     string
		first                    time.Time // when the project's first visitor came, at 16:00. From then on somebody came at 0:00 and 8:00 too
		before                   int64     // who counts as it begins
		night                    time.Time
		beforeNow, didNow, since int64
	}{
		// From the 279th day on people count. As it begins yesterday's are in their first day. Two came later that day.
		{"which is six weeks old", at(250, 16, 0), 30, at(292, 3, 30), 33, 11, 2},
		// From the 303rd day on, of which everybody has had their first day on the 305th, and nobody their second week.
		{"which is two weeks old", at(274, 16, 0), 0, at(305, 3, 30), 0, 0, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLab(t, visitors("v", 130, c.first)...)
			idea := l.create(t, does("invite_sent"), comesBack())
			try := l.start(t, idea, lastNight).GetTries()[0]
			if came := try.GetBefore().GetArrivalCount(); came != c.before || try.GetComparison().HasNeededCount() {
				t.Errorf("as it begins %d came before and it takes %d, want %d and no number", came, try.GetComparison().GetNeededCount(), c.before)
			}
			try = l.tonight(t, idea, c.night)
			if before, since := try.GetBefore(), try.GetSince(); before.GetArrivalCount() != c.beforeNow || before.GetDidCount() != c.didNow ||
				since.GetArrivalCount() != c.since || since.GetDidCount() != 1 || try.GetMoreDoIt() ||
				try.GetVerdict() != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE || try.GetComparison().GetDidCount() != 0 {
				t.Errorf("later the try is %v, want %d before and %d since, and that it needs more people", try, c.beforeNow, c.since)
			}
		})
	}
}

// Somebody can try what pug found without writing it down first.
func TestTryingWhatPugFound(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight, signup)
	found := l.whole(t, find(t, l.searched(t, signup), "invite_sent"))

	got := l.start(t, found, lastNight.Add(time.Hour))
	if got.GetId() != found.GetId() || !proto.Equal(got.GetTest(), found.GetTest()) || len(got.GetTries()) != 1 {
		t.Errorf("StartTry = %v, want what pug found, with a try: %v", got, found)
	}
	l.check(t, l.project, got)
	if by := l.count(t, "select count(*) from ideas where id = $1 and created_by = $2", got.GetId(), l.person); by != 1 {
		t.Error("nobody is named as who took it up")
	}
}

// One at a time for each outcome: nobody could tell which of two it was that helped.
func TestOneTryForEachOutcome(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	invite, search, back := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup), l.create(t, does("invite_sent"), comesBack())
	l.start(t, invite, at(290, 4, 0))
	l.start(t, back, at(290, 5, 0))
	l.wantRuns(t, "beside a try for another outcome", invite, "15 04:00 until")
	l.start(t, search, at(290, 6, 0))
	l.wantRuns(t, "after another one for its outcome", invite, "15 04:00 until 15 06:00")
	l.wantRuns(t, "the other one", search, "15 06:00 until")
	l.wantRuns(t, "the one for coming back", back, "15 05:00 until")

	l.start(t, invite, at(291, 7, 0))
	l.wantRuns(t, "tried again", invite, "16 07:00 until", "15 04:00 until 15 06:00")
	l.wantRuns(t, "the other one after that", search, "15 06:00 until 16 07:00")
	l.start(t, search, at(291, 7, 30))
	l.wantRuns(t, "ended again", invite, "16 07:00 until 16 07:30", "15 04:00 until 15 06:00")
	l.start(t, invite, at(291, 7, 45))

	// Pressing it twice changes nothing.
	l.asked = nil
	before := l.whole(t, invite)
	if got := l.start(t, invite, at(291, 8, 0)); !proto.Equal(got, before) || len(l.asked) != 0 {
		t.Errorf("a second press gives %v after the queries %q, want %v and none", got, l.asked, before)
	}
}

// What pug found has to become the project's idea, and it can have only so many.
func TestATryNeedsRoom(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	l.searches(t, lastNight, signup)
	found := find(t, l.searched(t, signup), "invite_sent")
	own := l.create(t, does("event_0"), signup)
	var last *ideasv1.Idea
	for i := range MaxPerProject - 1 {
		last = l.create(t, does(fmt.Sprint("event_", i+1)), signup)
	}
	l.start(t, own, at(290, 4, 0)) // its own ideas need none
	if _, err := l.press(t, found, l.shown(t, found), at(290, 5, 0)); !errors.Is(err, ErrLimit) {
		t.Errorf("StartTry = %v, want ErrLimit", err)
	}
	l.wantRuns(t, "what the project tries", own, "15 04:00 until")
	l.wantRuns(t, "what pug found", found)
	if n := l.count(t, "select count(*) from ideas where delete_time is null"); n != MaxPerProject {
		t.Errorf("the project has %d ideas, want still %d", n, MaxPerProject)
	}
	l.delete(t, last)
	l.start(t, found, at(290, 6, 0))
	l.wantRuns(t, "what pug found, with room for one more", found, "15 06:00 until")
}

// A press that fails leaves everything as it was. What the project tries goes on then.
func TestATryThatCannotBegin(t *testing.T) {
	l := invited(t)
	runs, other := l.create(t, does("search"), comesBack()), l.create(t, does("invite_sent"), comesBack())
	shown := l.start(t, runs, at(290, 4, 0)).GetTries()[0].GetId()
	check := func(what string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: StartTry = %v, want %v", what, err, want)
		}
		l.wantRuns(t, what, runs, "15 04:00 until")
		if n := l.count(t, "select count(*) from idea_tries"); n != 1 {
			t.Errorf("%s: %d tries are stored, want 1", what, n)
		}
	}
	begin := func(project string, idea *ideasv1.Idea) error {
		_, err := l.StartTry(t.Context(), project, "", l.person, idea.GetId(), shown, at(290, 5, 0))
		return err
	}
	l.asked = nil
	if err := begin(l.project, other); err != nil {
		t.Fatal(err)
	}
	reads := len(l.asked)
	l.exec(t, "delete from idea_tries where idea_id = $1", other.GetId())
	l.exec(t, "update idea_tries set end_time = null")
	unread := errors.New("no answer")
	for n := range reads {
		l.failOnly(n+1, unread)
		check(fmt.Sprintf("when read %d of %d fails", n+1, reads), begin(l.project, other), unread)
	}
	l.before = nil

	check("in another project", begin(l.other, other), ErrNotFound)
	check("without an idea", begin(l.project, ideasv1.Idea_builder{Id: proto.String("00000000000000000000")}.Build()), ErrNotFound)
	l.before = func() error { l.before = nil; l.delete(t, other); return nil }
	check("when somebody deletes it meanwhile", begin(l.project, other), ErrNotFound)
	check("when it was deleted", begin(l.project, other), ErrNotFound)
}

// Whoever gets an error reads that nothing has begun, so what the answer says besides is read before the try is stored.
func TestATryThatBeginsIsTold(t *testing.T) {
	for name, sql := range map[string]string{
		"the goals can't be read":            "alter table goals rename to no_goals",
		"an earlier try of it can't be read": "update idea_tries set state = '[]' where end_time is not null",
	} {
		t.Run(name, func(t *testing.T) {
			l := invited(t)
			idea, other := l.create(t, does("invite_sent"), comesBack()), l.create(t, does("search"), comesBack())
			l.start(t, idea, at(290, 4, 0))
			shown := l.start(t, other, at(290, 5, 0)).GetTries()[0].GetId()
			l.before = func() error { l.before = nil; l.exec(t, sql); return nil }
			if got, err := l.press(t, idea, shown, at(290, 6, 0)); err == nil || errors.Is(err, ErrTryRunning) {
				t.Errorf("StartTry = %v, %v, want the error of the read", got, err)
			}
			if n := l.count(t, "select count(*) from idea_tries where idea_id = $1 and end_time is null", other.GetId()); n != 1 {
				t.Error("the other idea isn't tried any more")
			}
			if n := l.count(t, "select count(*) from idea_tries"); n != 2 {
				t.Errorf("%d tries are stored, want the 2 from before", n)
			}
		})
	}
}

// Once a try is stored nothing more is read. If that failed, whoever pressed it would be told that nothing has begun.
func TestNothingIsReadOnceATryIsStored(t *testing.T) {
	l := invited(t)
	idea := l.create(t, does("invite_sent"), comesBack())
	l.exec(t, "create function lose_goals() returns trigger language plpgsql as 'begin alter table goals rename to no_goals; return null; end'")
	l.exec(t, "create trigger lose_goals after insert on idea_tries execute function lose_goals()")
	l.start(t, idea, at(290, 4, 0))
}

// Two people can press it on two servers at once. There is one try then, and both see it.
func TestTwoBeginATryAtOnce(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	shown := l.start(t, other, at(290, 3, 0)).GetTries()[0].GetId()
	elsewhere := NewService(l.pg, l.real, l.goals)
	l.before = func() error {
		l.before = nil
		_, err := elsewhere.StartTry(t.Context(), l.project, "", l.person, idea.GetId(), shown, at(290, 4, 1))
		return err
	}
	got, err := l.press(t, idea, shown, at(290, 4, 0))
	if err != nil {
		t.Fatal(err)
	}
	l.wantRuns(t, "after both", idea, "15 04:01 until")
	l.wantRuns(t, "what both wanted to end", other, "15 03:00 until 15 04:01")
	if !proto.Equal(got, l.whole(t, idea)) {
		t.Errorf("the slower one gets %v, want the try that runs", got)
	}
}

// A page can be older than what a colleague has begun since. Whoever presses there agreed to end what it shows and nothing else, so
// nothing begins and nothing ends. They hear that before pug counts anybody.
func TestATryEndsOnlyWhatThePageShows(t *testing.T) {
	l := newLab(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	elsewhere := l.start(t, l.create(t, does("search"), comesBack()), at(290, 1, 0)).GetTries()[0].GetId()
	refused := func(what, shown string, runs ...string) {
		t.Helper()
		l.asked = nil
		if got, err := l.press(t, idea, shown, at(290, 5, 0)); !errors.Is(err, ErrTryRunning) || len(l.asked) != 0 {
			t.Errorf("on a page that shows %s: StartTry = %v, %v after the queries %q, want ErrTryRunning and none", what, got, err, l.asked)
		}
		l.wantRuns(t, "on a page that shows "+what, idea)
		l.wantRuns(t, "what runs then", other, runs...)
	}
	logs := logged(t)
	first := l.start(t, other, at(290, 2, 0)).GetTries()[0].GetId()
	refused("nothing", "", "15 02:00 until")
	l.stop(t, other, first, at(290, 3, 0))
	second := l.start(t, other, at(290, 4, 0)).GetTries()[0].GetId()
	refused("one that has ended", first, "15 04:00 until", "15 02:00 until 15 03:00")
	refused("one for another outcome", elsewhere, "15 04:00 until", "15 02:00 until 15 03:00")
	if logs.Len() != 0 {
		t.Errorf("pug logs %s, want nothing, since nothing has failed", logs)
	}

	if _, err := l.press(t, idea, second, at(290, 6, 0)); err != nil {
		t.Fatalf("on a page that shows what runs: %v", err)
	}
	l.wantRuns(t, "on a page that shows what runs", idea, "15 06:00 until")
	l.wantRuns(t, "what ran before", other, "15 04:00 until 15 06:00", "15 02:00 until 15 03:00")
}

// When nothing else runs for the outcome, nothing has to end, whatever the page still shows.
func TestATryWhenNothingElseRuns(t *testing.T) {
	l := newLab(t)
	signup := reaches(does("signup"))
	idea, other, back := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup), l.create(t, does("search"), comesBack())
	ended := l.start(t, other, at(290, 1, 0)).GetTries()[0].GetId()
	elsewhere := l.start(t, back, at(290, 1, 0)).GetTries()[0].GetId()
	l.stop(t, other, ended, at(290, 2, 0))
	for i, shown := range []string{ended, elsewhere, ""} {
		began, err := l.press(t, idea, shown, at(290, 3+i, 0))
		if err != nil || !isTried(began) {
			t.Fatalf("on a page that shows %q: StartTry = %v, %v, want the idea with a try", shown, began, err)
		}
		// It is being tried now, so another press changes nothing and is no error either.
		l.asked = nil
		for _, shown := range []string{ended, elsewhere, ""} {
			if got, err := l.press(t, idea, shown, at(290, 3+i, 10)); err != nil || !proto.Equal(got, began) || len(l.asked) != 0 {
				t.Errorf("pressed again on a page that shows %q: StartTry = %v, %v after the queries %q, want %v and none", shown, got, err, l.asked, began)
			}
		}
		l.stop(t, idea, began.GetTries()[0].GetId(), at(290, 3+i, 20))
	}
	runs := l.start(t, other, at(290, 6, 0)).GetTries()[0].GetId()
	l.before = func() error { l.before = nil; l.stop(t, other, runs, at(290, 7, 1)); return nil }
	if _, err := l.press(t, idea, runs, at(290, 7, 0)); err != nil {
		t.Errorf("when a colleague stops the other one while pug counts: %v", err)
	}
	l.wantRuns(t, "once nothing else ran", idea, "15 07:00 until", "15 05:00 until 15 05:20", "15 04:00 until 15 04:20", "15 03:00 until 15 03:20")
	l.wantRuns(t, "what a colleague stopped", other, "15 06:00 until 15 07:01", "15 01:00 until 15 02:00")
	l.wantRuns(t, "the one for another outcome", back, "15 01:00 until")
}

// Pug counts for up to a minute, and a colleague can begin something else meanwhile. That goes on then, whoever pressed first hears of
// it, and what pug found stays what pug found.
func TestSomebodyBeginsAnotherTryMeanwhile(t *testing.T) {
	for name, ran := range map[string][]string{"while nothing runs": nil, "in place of what runs": {"15 04:00 until 15 05:01"}} {
		t.Run(name, func(t *testing.T) {
			l := invited(t)
			signup := reaches(does("signup"))
			l.goal(t, "Sign up", "signup")
			l.searches(t, lastNight, signup)
			found := l.whole(t, find(t, l.searched(t, signup), "invite_sent"))
			other, third := l.create(t, does("search"), signup), l.create(t, does("tour_taken"), signup)
			if ran != nil {
				l.start(t, other, at(290, 4, 0))
			}
			shown := l.shown(t, found)
			l.before = func() error { l.before = nil; l.start(t, third, at(290, 5, 1)); return nil }
			if got, err := l.press(t, found, shown, at(290, 5, 0)); !errors.Is(err, ErrTryRunning) {
				t.Errorf("StartTry = %v, %v, want ErrTryRunning", got, err)
			}
			l.wantRuns(t, "what the colleague began", third, "15 05:01 until")
			l.wantRuns(t, "what ran before", other, ran...)
			if got := l.whole(t, found); !proto.Equal(got, found) {
				t.Errorf("what pug found is %v, want still %v", got, found)
			}
			if n := l.count(t, "select count(*) from ideas where id = $1 and found and created_by is null", found.GetId()); n != 1 {
				t.Error("it has become the project's idea")
			}
		})
	}
}

// Two people can press two ideas on two servers at once, when both their pages show nothing. Who comes second waits until the first
// one's is stored, and hears of it.
func TestTwoBeginTwoTriesAtOnce(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	first, second := l.create(t, does("search"), signup), l.create(t, does("invite_sent"), signup)
	tx, err := l.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	// Who begins one locks its idea, and has to wait for that here.
	if _, err := tx.Exec(t.Context(), "select 1 from ideas where id = $1 for update", first.GetId()); err != nil {
		t.Fatal(err)
	}
	elsewhere := NewService(l.pg, l.real, l.goals)
	one, two := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := l.press(t, first, "", at(290, 4, 0))
		one <- err
	}()
	waits(t, l.store, 1, one)
	go func() {
		_, err := elsewhere.StartTry(t.Context(), l.project, "", l.person, second.GetId(), "", at(290, 4, 1))
		two <- err
	}()
	waits(t, l.store, 2, two)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-one; err != nil {
		t.Errorf("the first one gets %v", err)
	}
	if err := <-two; !errors.Is(err, ErrTryRunning) {
		t.Errorf("the second one gets %v, want ErrTryRunning", err)
	}
	l.wantRuns(t, "the first one's", first, "15 04:00 until")
	l.wantRuns(t, "the second one's", second)
}

// Whoever presses the same button on the same server shares what pug counts, but not with somebody whose page shows something else.
func TestTwoPagesThatDoNotShowTheSame(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	l.start(t, other, at(290, 4, 0))
	l.before = func() error {
		l.before = nil
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // or it would wait for the one that waits for it
		defer cancel()
		if got, err := l.StartTry(ctx, l.project, "", l.person, idea.GetId(), "", at(290, 5, 1)); !errors.Is(err, ErrTryRunning) {
			t.Errorf("on the page that shows nothing: StartTry = %v, %v, want ErrTryRunning", got, err)
		}
		return nil
	}
	l.start(t, idea, at(290, 5, 0))
	l.wantRuns(t, "on the page that shows what runs", idea, "15 05:00 until")
}

// A colleague can begin and stop a try of the same idea while pug still counts for somebody who pressed before. The one that runs isn't
// the newest then, and another press still changes nothing.
func TestTheTryThatRunsIsNotTheNewest(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	shown := l.start(t, other, at(290, 3, 0)).GetTries()[0].GetId()
	l.before = func() error {
		l.before = nil
		l.stop(t, other, shown, at(290, 4, 1))
		newer := l.start(t, idea, at(290, 4, 2)).GetTries()[0].GetId()
		l.stop(t, idea, newer, at(290, 4, 3))
		return nil
	}
	began, err := l.press(t, idea, shown, at(290, 4, 0))
	if err != nil {
		t.Fatal(err)
	}
	l.wantRuns(t, "after both", idea, "15 04:02 until 15 04:03", "15 04:00 until")
	l.asked = nil
	if got, err := l.press(t, idea, "", at(290, 5, 0)); err != nil || !proto.Equal(got, began) || len(l.asked) != 0 {
		t.Errorf("pressed again: StartTry = %v, %v after the queries %q, want %v and none", got, err, l.asked, began)
	}
}

func TestStoppingATry(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	const nowhere = "00000000000000000000"
	if got := l.stop(t, idea, nowhere, at(290, 4, 0)); !proto.Equal(got, l.whole(t, idea)) || len(got.GetTries()) != 0 {
		t.Errorf("without a try StopTry = %v, want the idea as it is", got)
	}
	began := l.start(t, idea, at(290, 5, 0))
	first := began.GetTries()[0].GetId()
	l.stop(t, other, first, at(290, 6, 0))
	l.wantRuns(t, "after somebody stopped it as another idea's", idea, "15 05:00 until")
	got := l.stop(t, idea, first, at(291, 7, 0))
	l.wantRuns(t, "stopped", idea, "15 05:00 until 16 07:00")
	if !proto.Equal(got, l.whole(t, idea)) || len(got.GetTries()) != 1 {
		t.Fatalf("StopTry = %v, want the idea as it is read, with its try", got)
	}
	// What it said stays.
	try := got.GetTries()[0]
	try.ClearEndTime()
	if !proto.Equal(try, began.GetTries()[0]) {
		t.Errorf("the try is %v, want still %v", try, began.GetTries()[0])
	}
	l.stop(t, idea, first, at(292, 8, 0))
	l.wantRuns(t, "stopped twice", idea, "15 05:00 until 16 07:00")
	second := l.start(t, idea, at(292, 9, 0)).GetTries()[0].GetId()
	l.wantRuns(t, "begun again", idea, "17 09:00 until", "15 05:00 until 16 07:00")
	// A page that was opened the day before still shows the first one. Whoever stops that doesn't mean what a colleague has begun since.
	got = l.stop(t, idea, first, at(292, 10, 0))
	l.wantRuns(t, "after the first one was stopped once more", idea, "17 09:00 until", "15 05:00 until 16 07:00")
	if !proto.Equal(got, l.whole(t, idea)) {
		t.Errorf("StopTry = %v, want the idea as it is, with what runs", got)
	}

	for name, project := range map[string]string{idea.GetId(): l.other, nowhere: l.project} {
		if _, err := l.StopTry(t.Context(), project, name, second, at(293, 0, 0)); !errors.Is(err, ErrNotFound) {
			t.Errorf("StopTry of %s in %s = %v, want ErrNotFound", name, project, err)
		}
	}
	l.wantRuns(t, "after somebody tried to from another project", idea, "17 09:00 until", "15 05:00 until 16 07:00")
}

// Whoever deletes an idea has nothing of it left to look at. Its tries come back with it.
func TestDeletingWhatIsTried(t *testing.T) {
	l := invited(t)
	signup := reaches(does("signup"))
	l.goal(t, "Sign up", "signup")
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
	first := l.start(t, idea, at(290, 1, 0)).GetTries()[0].GetId()
	stopped := l.stop(t, idea, first, at(290, 2, 0)).GetTries()[0]
	l.start(t, idea, lastNight)
	if err := l.Delete(t.Context(), l.other, idea.GetId()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete from another project = %v, want ErrNotFound", err)
	}
	l.wantRuns(t, "after somebody deleted it from another project", idea, "15 03:30 until", "15 01:00 until 15 02:00")
	if _, err := l.Update(t.Context(), l.project, idea.GetId(), "Invite somebody"); err != nil {
		t.Fatal(err)
	}
	l.delete(t, other)
	l.wantRuns(t, "after it got a name and another one was deleted", idea, "15 03:30 until", "15 01:00 until 15 02:00")
	l.delete(t, idea)
	if n := l.count(t, "select count(*) from idea_tries where end_time is null"); n != 0 {
		t.Errorf("%d tries run, want none", n)
	}
	l.searches(t, lastNight.Add(day), signup)
	found := find(t, l.searched(t, signup), "invite_sent")
	if tries := found.GetTries(); found.GetId() != idea.GetId() || len(tries) != 2 || !tries[0].HasEndTime() || !proto.Equal(tries[1], stopped) {
		t.Errorf("pug finds %v, want the idea with the try that has ended, and the one before as it was: %v", found, stopped)
	}
}

// olderDelete deletes an idea as a server does that doesn't know of tries, and olderCreate writes it down again there.
const (
	olderDelete = "update ideas set delete_time = now(), display_name = '', event = null, outcome = null where id = $1"
	olderCreate = "update ideas set delete_time = null, event = $2, outcome = $3 where id = $1"
)

// A server that doesn't know of tries runs beside this one during a rollout, and alone after a rollback. Whoever deletes an idea there
// ends its try all the same, and whoever writes it down again there doesn't say that they try it again.
func TestAnOlderServerDeletesWhatIsTried(t *testing.T) {
	l := newLab(t)
	signup := reaches(does("signup"))
	idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), comesBack())
	l.start(t, idea, at(290, 4, 0))
	l.start(t, other, at(290, 4, 0))
	var event, outcome []byte
	if err := l.pg.QueryRow(t.Context(), "select event, outcome from ideas where id = $1", idea.GetId()).Scan(&event, &outcome); err != nil {
		t.Fatal(err)
	}
	l.exec(t, olderDelete, idea.GetId())
	l.exec(t, olderCreate, idea.GetId(), event, outcome)
	if tries := l.whole(t, idea).GetTries(); len(tries) != 1 || !tries[0].HasEndTime() {
		t.Errorf("deleted and written down again, its tries are %v, want the one that has ended", tries)
	}
	l.wantRuns(t, "what the project still tries", other, "15 04:00 until")
}

// The time of a press is taken before pug reads who came, so the later of two can be stored first. And the database ends what belongs
// to a deleted idea by its own clock.
func TestNoTryEndsBeforeItBegan(t *testing.T) {
	l := newLab(t)
	signup := reaches(does("signup"))
	for name, end := range map[string]func(idea *ideasv1.Idea){
		"somebody begins another one": func(*ideasv1.Idea) { l.start(t, l.create(t, does("search"), signup), at(290, 3, 59)) },
		"somebody stops it":           func(idea *ideasv1.Idea) { l.stop(t, idea, idea.GetTries()[0].GetId(), at(290, 3, 59)) },
		"somebody deletes its idea": func(idea *ideasv1.Idea) {
			l.exec(t, "update idea_tries set start_time = '2999-01-01Z'")
			l.delete(t, idea)
		},
	} {
		l.exec(t, "delete from idea_tries")
		idea := l.start(t, l.create(t, does("invite_sent"), signup), at(290, 4, 0))
		end(idea)
		if n := l.count(t, "select count(*) from idea_tries where idea_id = $1 and end_time = start_time", idea.GetId()); n != 1 {
			t.Errorf("when %s, its try doesn't end when it began", name)
		}
	}
}

// A try that can't be read must not keep an assistant from the project's ideas, which it gets without tries. Nor must it keep the page
// from the others once its idea is deleted.
func TestATryThatCannotBeRead(t *testing.T) {
	l := newLab(t)
	signup := reaches(does("signup"))
	other, idea := l.create(t, does("search"), signup), l.create(t, does("invite_sent"), signup)
	l.start(t, idea, at(290, 4, 0))
	check := func(what string) {
		t.Helper()
		got, err := l.ListWithoutTries(t.Context(), l.project)
		if err != nil || len(got) != 2 || !proto.Equal(got[0], idea) || !proto.Equal(got[1], other) {
			t.Errorf("%s: ListWithoutTries = %v, %v, want both ideas, and no try", what, got, err)
		}
	}
	check("while it is tried")
	l.exec(t, "update idea_tries set state = '[]'")
	check("with a try that can't be read")
	l.whole(t, other)
	if got, err := l.List(t.Context(), l.project); err == nil {
		t.Errorf("List = %v, want an error, or the page would say that nobody tries it", got)
	}

	// Whoever gets an error has to know that nothing was stored.
	if got, err := l.Update(t.Context(), l.project, idea.GetId(), "Invite"); err == nil {
		t.Errorf("Update = %v, want an error", got)
	}
	if got, err := l.Test(t.Context(), l.project, "", idea.GetId(), lastNight); err == nil {
		t.Errorf("Test = %v, want an error", got)
	}
	l.delete(t, idea)
	l.check(t, l.project, other)
	if got, err := l.Create(t.Context(), l.project, l.person, does("invite_sent"), signup); err == nil {
		t.Errorf("Create = %v, want an error", got)
	}
	l.check(t, l.project, other)
	if n := l.count(t, "select count(*) from ideas where display_name <> '' or test is not null"); n != 0 {
		t.Error("something was stored all the same")
	}
}

// A try never goes on without its idea, where nobody could stop it. Whoever deletes the idea while a colleague begins to try it waits
// until that has begun, and ends it then, also on an older server.
func TestDeletingWhatSomebodyBeginsToTry(t *testing.T) {
	for name, remove := range map[string]func(l *lab, id string) error{
		"here":               func(l *lab, id string) error { return l.Delete(t.Context(), l.project, id) },
		"on an older server": func(l *lab, id string) error { _, err := l.pg.Exec(t.Context(), olderDelete, id); return err },
	} {
		t.Run(name, func(t *testing.T) {
			l := invited(t)
			signup := reaches(does("signup"))
			idea, other := l.create(t, does("invite_sent"), signup), l.create(t, does("search"), signup)
			shown := l.start(t, other, at(290, 4, 0)).GetTries()[0].GetId()
			tx, err := l.pg.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			// Who begins one ends the other, and has to wait for it here.
			if _, err := tx.Exec(t.Context(), "select 1 from idea_tries for update"); err != nil {
				t.Fatal(err)
			}
			began, deleted := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := l.press(t, idea, shown, at(290, 5, 0))
				began <- err
			}()
			waits(t, l.store, 1, began)
			go func() { deleted <- remove(l, idea.GetId()) }()
			waits(t, l.store, 2, deleted)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-began; err != nil {
				t.Errorf("StartTry = %v, want that it began before the idea was deleted", err)
			}
			if err := <-deleted; err != nil {
				t.Errorf("deleting = %v once the try had begun", err)
			}
			if n := l.count(t, "select count(*) from idea_tries where end_time is null"); n != 0 {
				t.Errorf("%d tries go on, want none without its idea", n)
			}
		})
	}
}

// And whoever begins to try what is just being deleted finds no such idea.
func TestTryingWhatSomebodyDeletes(t *testing.T) {
	l := invited(t)
	idea := l.create(t, does("invite_sent"), reaches(does("signup")))
	tx, err := l.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), olderDelete, idea.GetId()); err != nil {
		t.Fatal(err)
	}
	began := make(chan error, 1)
	go func() {
		_, err := l.press(t, idea, "", at(290, 4, 0))
		began <- err
	}()
	waits(t, l.store, 1, began)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-began; !errors.Is(err, ErrNotFound) {
		t.Errorf("StartTry = %v, want ErrNotFound", err)
	}
	if n := l.count(t, "select count(*) from idea_tries"); n != 0 {
		t.Errorf("%d tries are stored, want none", n)
	}
}

// brought are visitors from first on, one every two hours until a day. Two in three invite a friend. Of those who do, and of the
// others, so many in ten sign up that day and are back 8 days later.
func brought(first, until time.Time, invited, others int) []testutil.Event {
	var out []testutil.Event
	for i := 0; first.Before(until); i, first = i+1, first.Add(2*time.Hour) {
		who := fmt.Sprint("w", i)
		kind, stay := "invite_sent", invited
		if i%3 == 2 {
			kind, stay = "search", others
		}
		out = append(out, sees(who, first, "/"), acts(who, first.Add(time.Minute), kind))
		if i/3%10 < stay {
			out = append(out, acts(who, first.Add(5*time.Minute), "signup"), sees(who, first.Add(8*day), "/"))
		}
	}
	return out
}

// tried is a lab whose project has tried an idea since lastNight, after which two in three do it, and one in three before.
func tried(t *testing.T, outcome *ideasv1.Outcome, until time.Time, invited, others int) (*lab, *ideasv1.Idea) {
	t.Helper()
	l := newLab(t, append(visitors("v", 492, at(126, 2, 0)), brought(at(290, 5, 0), until, invited, others)...)...)
	idea := l.create(t, does("invite_sent"), outcome)
	return l, l.start(t, idea, lastNight)
}

// tonight is an idea's newest try after a pass.
func (l *lab) tonight(t *testing.T, idea *ideasv1.Idea, now time.Time) *ideasv1.Try {
	t.Helper()
	if err := l.TryPass(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	tries := l.whole(t, idea).GetTries()
	if len(tries) == 0 {
		t.Fatal("nobody tries it any more")
	}
	return tries[0]
}

// A try from the press to its end, on events.
func TestATryNightByNight(t *testing.T) {
	signup := reaches(does("signup"))
	for _, c := range []struct {
		name            string
		outcome         *ideasv1.Outcome
		invited, others int // of ten, how many reach it
		want            ideasv1.TryResult
		first, last     int // the nights between which it ends
	}{
		// For signing up, more of them do it once a week is over, and by then it holds up.
		{"it helps people sign up", signup, 9, 2, ideasv1.TryResult_TRY_RESULT_WORKS, 8, 8},
		// Two weeks later for coming back, once enough of them had theirs.
		{"it helps people come back", comesBack(), 9, 2, ideasv1.TryResult_TRY_RESULT_WORKS, 17, 24},
		// Clear after a few days, and sure 13 nights later.
		{"it keeps them from signing up", signup, 2, 9, ideasv1.TryResult_TRY_RESULT_DID_NOT_HELP, 16, 23},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, idea := tried(t, c.outcome, at(290+c.last+1, 0, 0), c.invited, c.others)
			began := idea.GetTries()[0]
			perDay, sure := int64(12), 0
			for night := 1; ; night++ {
				if night > c.last {
					t.Fatalf("it has no result after %d nights", c.last)
				}
				try := l.tonight(t, idea, lastNight.Add(time.Duration(night)*day))
				// The first came at 5:00, so 10 came on that day.
				days := int64(night)
				if c.outcome.HasSecondWeekReturn() {
					days-- // whoever came yesterday is in their first day
				}
				came := max(0, perDay*days-2)
				if since := try.GetSince(); since.GetArrivalCount() != came || since.GetDidCount() != came-came/3 {
					t.Errorf("night %d: %v since it began, want %d of whom %d did it", night, since, came, came-came/3)
				}
				if before := try.GetBefore(); before.GetArrivalCount() != 84 || before.GetDidCount() != 28 {
					t.Errorf("night %d: %v before, want 84 of whom 28 did it", night, before)
				}
				if !proto.Equal(try.GetStartTime(), began.GetStartTime()) || try.HasEndTime() {
					t.Errorf("night %d: it runs from %v until %v", night, try.GetStartTime().AsTime(), try.GetEndTime().AsTime())
				}
				week := night >= 8
				if c.outcome.HasSecondWeekReturn() {
					week = night >= 9
				}
				if try.GetMoreDoIt() != week {
					t.Errorf("night %d: more_do_it = %t, want %t", night, try.GetMoreDoIt(), week)
				}
				if sure == 0 && try.GetVerdict() == ideasv1.Verdict_VERDICT_OTHER_WAY {
					sure = night + 13
				}
				if expected := try.GetComparison().GetExpectedTime().AsTime(); sure > 0 && !try.HasResult() && !expected.Equal(at(290+sure, 0, 0)) {
					t.Errorf("night %d: pug will be sure at %v, want night %d", night, expected, sure)
				}
				if !try.HasResult() {
					continue
				}
				if try.GetResult() != c.want || night < c.first || sure > 0 && night != sure {
					t.Errorf("it ended on night %d with %v, want %v between night %d and %d, or on night %d", night, try.GetResult(), c.want, c.first, c.last, sure)
				}
				// Nobody looks at it any more, and it stays until somebody ends it.
				l.asked = nil
				if after := l.tonight(t, idea, lastNight.Add(time.Duration(night+1)*day)); !proto.Equal(after, try) || len(l.asked) != 0 {
					t.Errorf("the night after it is %v after the queries %q, want it as it was", after, l.asked)
				}
				return
			}
		})
	}
}

// Two weeks are 14 nights on which pug looked. One on which it can't read, or on which the job doesn't run, adds nothing, so the day on
// which it will be sure moves on.
func TestNightsWithoutALook(t *testing.T) {
	l, idea := tried(t, reaches(does("signup")), at(307, 0, 0), 2, 9) // it keeps them from signing up
	look := func(night, sure int) {
		t.Helper()
		try := l.tonight(t, idea, lastNight.Add(time.Duration(night)*day))
		if expected := try.GetComparison().GetExpectedTime().AsTime(); try.GetVerdict() != ideasv1.Verdict_VERDICT_OTHER_WAY || !expected.Equal(at(290+sure, 0, 0)) {
			t.Errorf("night %d: pug says %v and will be sure at %v, want night %d", night, try.GetVerdict(), expected, sure)
		}
	}
	look(10, 23)
	l.before = func() error { return errors.New("no answer") }
	if err := l.TryPass(t.Context(), lastNight.Add(11*day)); err == nil {
		t.Error("pug looked at it, want that it couldn't")
	}
	l.before = nil
	look(12, 24)
	look(16, 27)
}

// A run that has lost its lock can store what it said of the night before after the next one has begun, which goes on from there.
func TestATryGoesOnFromWhatIsStored(t *testing.T) {
	l, idea := tried(t, reaches(does("signup")), at(307, 0, 0), 2, 9) // it keeps them from signing up
	first := l.start(t, l.create(t, does("search"), comesBack()), lastNight)
	l.tonight(t, idea, lastNight.Add(10*day))
	l.exec(t, "update idea_tries set look_time = $2 where idea_id = $1", first.GetId(), lastNight)
	l.before = func() error {
		l.before = nil
		l.exec(t, "update idea_tries set ending_nights = 12 where idea_id = $1", idea.GetId())
		return nil
	}
	// The 13th night of 14.
	try := l.tonight(t, idea, lastNight.Add(11*day))
	if got, want := try.GetComparison().GetExpectedTime().AsTime(), at(302, 0, 0); !got.Equal(want) {
		t.Errorf("pug will be sure at %v, want %v", got, want)
	}
}

// Nobody is kept waiting for more than a year either when pug can't look at it any more, as where a project has become too big for the
// query. What pug said last stays.
func TestAYearWithoutALook(t *testing.T) {
	for name, c := range map[string]struct {
		unread error
		fails  bool // whether the job fails
	}{
		"no answer": {errors.New("no answer"), true},
		"too big":   {&insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "at a limit"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l, idea := tried(t, reaches(does("signup")), at(293, 0, 0), 9, 2)
			was := l.tonight(t, idea, lastNight.Add(3*day))
			if was.HasResult() || !was.GetComparison().HasNeededCount() || !was.GetComparison().HasExpectedTime() {
				t.Fatalf("after three nights it is %v, want that it needs more people", was)
			}
			l.before = func() error { return c.unread }
			after := func(days int) *ideasv1.Try {
				t.Helper()
				if err := l.TryPass(t.Context(), lastNight.Add(time.Duration(days)*day)); (err != nil) != c.fails {
					t.Errorf("TryPass = %v after %d days, want an error = %t", err, days, c.fails)
				}
				return l.whole(t, idea).GetTries()[0]
			}
			if got := after(364); !proto.Equal(got, was) {
				t.Errorf("after 364 days it is %v, want still %v", got, was)
			}
			want := proto.Clone(was).(*ideasv1.Try)
			want.SetResult(ideasv1.TryResult_TRY_RESULT_CANNOT_TELL)
			want.GetComparison().ClearNeededCount()
			want.GetComparison().ClearExpectedTime()
			if got := after(365); !proto.Equal(got, want) {
				t.Errorf("after a year it is %v, want %v", got, want)
			}
			if n := l.count(t, "select count(*) from idea_tries where state ?| array['id', 'startTime']"); n != 0 {
				t.Error("its id or its start is stored twice")
			}
		})
	}
}

// Pug looks at a try night after night, so a try has the range of an idea's later tests from its first night on. Else luck would end
// more of them.
func TestATryHasTheWiderRange(t *testing.T) {
	signup := reaches(does("signup"))
	events := inTurns(205)
	l := newLab(t, events...)
	insert(t, l.ch, l.other, events)
	own := l.createIn(t, l.other, does("invite_sent"), signup)
	if got, err := l.Test(t.Context(), l.other, "", own.GetId(), lastNight); err != nil || got.GetTest().GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP {
		t.Fatalf("an idea's first test says %v, %v, want that it holds up, or the width decides nothing here", got.GetTest(), err)
	}
	idea := l.create(t, does("invite_sent"), signup)
	l.start(t, idea, at(204, 12, 0)) // before the first of them came
	if got := l.tonight(t, idea, lastNight); got.GetVerdict() != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
		t.Errorf("a try with the same people says %v, want that it needs more", got)
	}
}

// Who came before the press on its day belongs neither to the time before it nor to the time since.
func TestWhoCameOnTheDayItBegan(t *testing.T) {
	l := newLab(t, append(visitors("v", 492, at(126, 2, 0)), brought(at(290, 1, 0), at(291, 0, 0), 9, 2)...)...)
	idea := l.create(t, does("invite_sent"), reaches(does("signup")))
	l.start(t, idea, at(290, 12, 0))
	// From 1:00 on one came every two hours: six before noon, and six after it.
	try := l.tonight(t, idea, at(291, 3, 30))
	if before, since := try.GetBefore().GetArrivalCount(), try.GetSince().GetArrivalCount(); before != 84 || since != 6 {
		t.Errorf("%d came before and %d since, want 84 and 6", before, since)
	}
	if did, of := try.GetComparison().GetDidCount(), try.GetSince().GetDidCount(); did != 4 || of != 4 {
		t.Errorf("%d and %d did it since, want 4", did, of)
	}
}

// More people do what is new since the press only because it wasn't there before. So the weeks before begin with it, by the hour.
// Somebody on the team who tried it out earlier doesn't make it older, and neither do other events of its kind.
func TestTryingWhatIsNew(t *testing.T) {
	tour, signup := does("page_view", is(attribution.PropPathname, "/tour")), reaches(does("signup"))
	// Somebody comes at ten past every hour. One in three looks at the tour once it is there. Three in four of them sign up, and one
	// in four of the others.
	hourly := func(first, there time.Time) []testutil.Event {
		var out []testutil.Event
		for i, when := 0, first; when.Before(at(298, 0, 0)); i, when = i+1, when.Add(time.Hour) {
			who := fmt.Sprint("h", i)
			out = append(out, sees(who, when, "/"))
			looks := i%3 == 0 && !when.Before(there)
			if looks {
				out = append(out, sees(who, when.Add(time.Minute), "/tour"))
			}
			if looks == (i/3%4 > 0) {
				out = append(out, acts(who, when.Add(5*time.Minute), "signup"))
			}
		}
		return out
	}
	for _, c := range []struct {
		name         string
		outcome      *ideasv1.Outcome
		first, there time.Time // when the first visitor came, and when the tour did
		team         bool      // somebody tries it out on the 278th
		came, did    int64     // before the press
		perDay       int64     // how many do it, by which pug says when there will be an answer. 0 when it names no day
		more         bool
	}{
		{"it was always there", signup, at(255, 0, 10), at(255, 0, 0), false, 28 * 24, 28 * 8, 8, false},
		{"it came three evenings before", signup, at(255, 0, 10), at(287, 18, 0), true, 6 + 2*24, 2 + 2*8, 8, false},
		// Whoever launches something and presses the next day means the launch.
		{"it came the evening before", signup, at(255, 0, 10), at(289, 18, 0), false, 28 * 24, 2, 0, true},
		{"it came after the press", signup, at(255, 0, 10), at(290, 4, 0), false, 28 * 24, 0, 0, true},
		// A tenth of the ten days is over when a tenth of them have done it.
		{"everything is new", signup, at(280, 0, 10), at(280, 0, 0), false, 9 * 24, 9 * 8, 8, false},
		// Here people count from the 278th day on, so a quarter of the time before the press is three days. Of the 52 who did it in
		// it a tenth had by three in the morning after.
		{"it came in a project of six weeks", comesBack(), at(250, 0, 10), at(283, 12, 0), false, 21 + 5*24, 7 + 5*8, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := hourly(c.first, c.there)
			if c.team {
				events = append(events, sees("team", at(278, 15, 0), "/"))
				for i := range 5 {
					events = append(events, sees("team", at(278, 15, i+1), "/tour"))
				}
			}
			l := newLab(t, events...)
			idea := l.create(t, tour, c.outcome)
			began, when := l.start(t, idea, lastNight).GetTries()[0].GetComparison(), time.Time{}
			if c.perDay > 0 {
				when = lastNight.Add(time.Duration(began.GetNeededCount()) * day / time.Duration(c.perDay))
			}
			if began.HasExpectedTime() != !when.IsZero() || !when.IsZero() && !began.GetExpectedTime().AsTime().Equal(when) {
				t.Errorf("as it begins it takes %d until %v, want %v", began.GetNeededCount(), began.GetExpectedTime().AsTime(), when)
			}
			try := l.tonight(t, idea, at(298, 3, 30))
			if before := try.GetBefore(); before.GetArrivalCount() != c.came || before.GetDidCount() != c.did || try.GetMoreDoIt() != c.more {
				t.Errorf("before it began came %v and more_do_it = %t, want %d of whom %d did it, and %t", before, try.GetMoreDoIt(), c.came, c.did, c.more)
			}
		})
	}
}

// Five on the team who look at the new button every day aren't more people, though each day of each is another visit.
func TestManyVisitsOfAFew(t *testing.T) {
	events := append(visitors("v", 492, at(126, 2, 0)), visitors("w", 33, at(290, 5, 0))...)
	comes := func(who string, d int, kind string) {
		events = append(events, sees(who, at(d, 12, 0), "/"), acts(who, at(d, 12, 1), kind))
	}
	for i := range 6 { // before the try
		comes(fmt.Sprint("b", i), 270+i, "tour_taken")
	}
	for d := range 10 {
		for i := range 5 {
			comes(fmt.Sprint("t", i), 290+d, "tour_taken")
		}
		comes(fmt.Sprint("n", d), 290+d, "quiz_done")
	}
	l := newLab(t, events...)
	team := l.start(t, l.create(t, does("tour_taken"), reaches(does("signup"))), lastNight)
	ten := l.start(t, l.create(t, does("quiz_done"), reaches(does("order_placed"))), lastNight)
	for _, c := range []struct {
		idea *ideasv1.Idea
		did  int64
		want bool
	}{{team, 50, false}, {ten, 10, true}} {
		try := l.tonight(t, c.idea, lastNight.Add(11*day))
		if did, more := try.GetSince().GetDidCount(), try.GetMoreDoIt(); did != c.did || more != c.want {
			t.Errorf("%s: %d visits since with it, and more_do_it = %t, want %d and %t", c.idea.GetEvent().GetKind(), did, more, c.did, c.want)
		}
	}
}

// Anybody can make up systems and sources. They take no more room than so many.
func TestManySourcesOfATry(t *testing.T) {
	var events []testutil.Event
	for i := range mostSources + 200 {
		e := sees(fmt.Sprint("x", i), at(280, 0, 0).Add(time.Duration(i)*time.Minute), "/")
		events = append(events, with(e, "$os", fmt.Sprint("System ", i)))
	}
	for i := range 20 { // from where most came, which is neither the first nor the last by its name
		events = append(events, with(sees(fmt.Sprint("y", i), at(282, 0, i), "/"), "$os", "System 700"))
	}
	l := newLab(t, events...)
	n := night{start: at(283, 0, 0), now: at(283, 0, 0)}
	idea := about(does("signup"), does("invite_sent"))[0].Idea
	if err := l.turnouts(t.Context(), l.project, idea, time.Time{}, &n); err != nil {
		t.Fatal(err)
	}
	if len(n.sources) != mostSources {
		t.Fatalf("it has %d sources, want the %d from where most came", len(n.sources), mostSources)
	}
	if n.sources[0].before.came != 21 {
		t.Errorf("first is a source with %v, want the one of 21", n.sources[0])
	}
	if all := total(n.days).before.came; all != mostSources+220 {
		t.Errorf("%v came by the days, want all %d", all, mostSources+220)
	}
}

// Each has its turn once a day, in the first run after its project's midnight.
func TestTryPassLooksOnceADay(t *testing.T) {
	l := newLab(t)
	names := map[string]string{}
	for name, zone := range map[string]string{"India": "Asia/Kolkata", "California": "America/Los_Angeles", "no zone": ""} {
		id := l.live(t, zone)
		names[id] = name
		if _, err := l.StartTry(t.Context(), id, zone, l.person, l.createIn(t, id, does("invite_sent"), reaches(does("signup"))).GetId(), "", at(290, 12, 0)); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string][]string{}
	for hour := range 48 {
		now := at(290, 13+hour, 40)
		before := len(l.about)
		if err := l.TryPass(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		for _, id := range slices.Compact(l.about[before:]) {
			got[names[id]] = append(got[names[id]], now.Format("2 15:04"))
		}
	}
	for name, want := range map[string][]string{
		"India": {"15 18:40", "16 18:40"}, "California": {"16 08:40", "17 08:40"}, "no zone": {"16 00:40", "17 00:40"},
	} {
		if !slices.Equal(got[name], want) {
			t.Errorf("%s had its turns at %q, want %q", name, got[name], want)
		}
	}
}

// twoTries is a lab with a try in each of two projects, that of l.project begun first. Somebody new has come to both since, so
// what a look finds differs from what the press stored.
func twoTries(t *testing.T) (l *lab, first, second *ideasv1.Idea) {
	t.Helper()
	l, first, second = twoIdeas(t)
	for i, idea := range []*ideasv1.Idea{first, second} {
		project := []string{l.project, l.other}[i]
		if _, err := l.StartTry(t.Context(), project, "", l.person, idea.GetId(), "", at(289, 10+i, 0)); err != nil {
			t.Fatal(err)
		}
		insert(t, l.ch, project, visitors("x", 1, at(289, 13, 0)))
	}
	return l, first, second
}

// state is what is stored of an idea's only try, and when pug last looked at it.
func (l *lab) state(t *testing.T, idea *ideasv1.Idea) (state string, looked time.Time) {
	t.Helper()
	if err := l.pg.QueryRow(t.Context(), "select state, look_time from idea_tries where idea_id = $1", idea.GetId()).Scan(&state, &looked); err != nil {
		t.Fatal(err)
	}
	return state, looked.UTC()
}

// tryTurns runs a pass and returns the projects whose tries had their turn, in that order.
func (l *lab) tryTurns(t *testing.T, now time.Time) []string {
	t.Helper()
	l.about = nil
	if err := l.TryPass(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	return slices.Compact(l.about)
}

func TestTryPassTakesTurns(t *testing.T) {
	l, first, second := twoTries(t)
	l.exec(t, "update idea_tries set look_time = $2 where idea_id = $1", first.GetId(), at(289, 12, 0))
	l.exec(t, "update idea_tries set look_time = $2 where idea_id = $1", second.GetId(), at(288, 12, 0))
	if got, want := l.tryTurns(t, lastNight), []string{l.other, l.project}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want who was looked at the longest ago first: %q", got, want)
	}
	if got := l.tryTurns(t, lastNight.Add(time.Hour)); len(got) != 0 {
		t.Errorf("an hour later the turns were %q, want none", got)
	}
}

// One that can't be read stays as it was, waits for the next night, and keeps nobody else from a turn.
func TestTryPassWhenReadsFail(t *testing.T) {
	logs := logged(t)
	l, first, second := twoTries(t)
	before, _ := l.state(t, first)
	other, _ := l.state(t, second)
	unread := errors.New("no answer")
	l.before = func() error {
		if l.about[len(l.about)-1] == l.project {
			return unread
		}
		return nil
	}
	if got, want := l.tryTurns(t, lastNight), []string{l.project, l.other}; !slices.Equal(got, want) {
		t.Errorf("the turns were %q, want %q", got, want)
	}
	if want := "looked=1 failed=1 left=0"; !strings.Contains(logs.String(), want) {
		t.Errorf("the pass says %q, want %s", logs, want)
	}
	if state, looked := l.state(t, first); state != before || !looked.Equal(lastNight) {
		t.Errorf("what can't be read is now %s, looked at at %v, want still %s, and %v", state, looked, before, lastNight)
	}
	if state, _ := l.state(t, second); state == other {
		t.Error("the other one is still as it was")
	}
	if got := l.tryTurns(t, lastNight.Add(time.Hour)); len(got) != 0 {
		t.Errorf("an hour later the turns were %q, want none", got)
	}

	// The job fails only when nothing can be read at all.
	l.before = func() error { return unread }
	if err := l.TryPass(t.Context(), lastNight.Add(day)); err == nil {
		t.Error("TryPass worked though it could look at nothing")
	}
	l.before = func() error {
		return &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "at a limit"}
	}
	if err := l.TryPass(t.Context(), lastNight.Add(2*day)); err != nil {
		t.Errorf("TryPass = %v, want no error for projects that are too big for a query", err)
	}
}

// Whatever had a turn when the pass began can have lost it by then.
func TestATryThatLostItsTurn(t *testing.T) {
	for _, c := range []struct {
		name string
		sql  string // of the second try's idea and project
		want bool   // whether it still has its turn
	}{
		{"nothing happened", "select $1::text, $2::text", true},
		{"somebody ended it", "update idea_tries set end_time = now() where idea_id = $1 and project_id = $2", false},
		{"another run looked at it", "update idea_tries set look_time = '2026-12-15 02:00Z' where idea_id = $1 and project_id = $2", false},
		{"a run of the night before gave it its result",
			`update idea_tries set state = state || '{"result": "TRY_RESULT_WORKS"}' where idea_id = $1 and project_id = $2`, false},
		{"its project was deleted", "update projects set deletion_time = now() where id = $2 and $1 <> ''", false},
		{"its project has another time zone", "update projects set reporting_timezone = 'Asia/Tokyo' where id = $2 and $1 <> ''", false},
		{"its idea was deleted", "delete from ideas where id = $1 and project_id = $2", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := logged(t)
			l, _, second := twoTries(t)
			l.before = func() error {
				l.before = nil
				l.exec(t, c.sql, second.GetId(), l.other)
				return nil
			}
			want := []string{l.project}
			if c.want {
				want = append(want, l.other)
			}
			if got := l.tryTurns(t, lastNight); !slices.Equal(got, want) {
				t.Errorf("the turns were %q, want %q", got, want)
			}
			if said := fmt.Sprintf("looked=%d failed=0 left=0", len(want)); !strings.Contains(logs.String(), said) {
				t.Errorf("the pass says %q, want %s", logs, said)
			}
		})
	}
}

// What somebody ends while pug looks at it stays as it was then, and a run that lost its lock doesn't overwrite a later one.
func TestATryThatChangesWhilePugLooks(t *testing.T) {
	for name, sql := range map[string]string{
		"somebody ended it":        "update idea_tries set end_time = now() where idea_id = $1",
		"another run looked at it": "update idea_tries set look_time = look_time + interval '1 minute' where idea_id = $1",
	} {
		t.Run(name, func(t *testing.T) {
			l, first, _ := twoTries(t)
			before, _ := l.state(t, first)
			l.before = func() error {
				l.before = nil
				l.exec(t, sql, first.GetId())
				return nil
			}
			l.tryTurns(t, lastNight)
			if state, _ := l.state(t, first); state != before {
				t.Errorf("it is now %s, want still %s", state, before)
			}
		})
	}
}

// What has ended or has a result isn't looked at, nor what belongs to a deleted project or to a newer version.
func TestTryPassLooksOnlyAtWhatIsOpen(t *testing.T) {
	for name, sql := range map[string]string{
		"it has ended":            "update idea_tries set end_time = now() where idea_id = $1",
		"it has a result":         `update idea_tries set state = state || '{"result": "TRY_RESULT_WORKS"}' where idea_id = $1`,
		"its project was deleted": "update projects set deletion_time = now() where id = (select project_id from ideas where id = $1)",
		"its outcome is unknown":  `update ideas set outcome = '{"thirdWeekReturn": {}}' where id = $1`,
		"its idea was deleted":    olderDelete,
	} {
		t.Run(name, func(t *testing.T) {
			l, first, _ := twoTries(t)
			l.exec(t, sql, first.GetId())
			if got, want := l.tryTurns(t, lastNight), []string{l.other}; !slices.Equal(got, want) {
				t.Errorf("the turns were %q, want %q", got, want)
			}
			// Nor does the job fail when there is no other.
			l.exec(t, "delete from idea_tries where idea_id <> $1", first.GetId())
			if got := l.tryTurns(t, lastNight.Add(day)); len(got) != 0 {
				t.Errorf("alone it had the turns %q, want none", got)
			}
		})
	}
}

func TestTryPassStopsInTime(t *testing.T) {
	l, _, _ := twoTries(t)
	l.asked = nil
	short, cancel := context.WithTimeout(t.Context(), lastStart-time.Second)
	defer cancel()
	if err := l.TryPass(short, lastNight); err != nil || len(l.asked) != 0 {
		t.Errorf("TryPass = %v after %q, want that it starts nothing", err, l.asked)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	l.before = func() error { stop(); return ctx.Err() }
	if err := l.TryPass(ctx, lastNight); !errors.Is(err, context.Canceled) || len(l.asked) != 1 {
		t.Errorf("a pass that was stopped = %v after %q, want why after one query", err, l.asked)
	}
	l.before = nil
	if got, want := l.tryTurns(t, lastNight.Add(time.Hour)), []string{l.other}; !slices.Equal(got, want) {
		t.Errorf("the next pass has the turns %q, want what the other one left: %q", got, want)
	}
}
