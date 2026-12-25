package ideas

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// today is 14 days after the last of the made-up people came, whose second week is over.
var today = time.Date(2026, 6, 13, 0, 0, 0, 0, time.UTC)

// lookAt looks at the first idea of a crowd that came until 14 days ago, written down at written.
func lookAt(c crowd, tries int, written time.Time) found {
	return look(c, asked{tries: tries, comesBack: true, written: written}, today.AddDate(0, 0, -14))
}

// lookAtIdea looks at one of several ideas of such a crowd.
func lookAtIdea(c crowd, idea int) found {
	return look(c, asked{idea: idea, tries: 1, comesBack: true, written: today}, today.AddDate(0, 0, -14))
}

func TestVerdicts(t *testing.T) {
	tests := []struct {
		want ideasv1.Verdict
		made made
	}{
		{ideasv1.Verdict_VERDICT_HOLDS_UP, made{n: 6_000, marks: []mark{{often: 0.03, lift: 1.5}}}},
		{ideasv1.Verdict_VERDICT_ONLY_KEEN, made{n: 20_000, marks: []mark{{often: 0.03}}}},
		{ideasv1.Verdict_VERDICT_NO_DIFFERENCE, made{n: 20_000, stays: 0.3, alike: true, marks: []mark{{often: 0.03}}}},
		{ideasv1.Verdict_VERDICT_OTHER_WAY, made{n: 6_000, marks: []mark{{often: 0.03, lift: 0.5}}}},
		{ideasv1.Verdict_VERDICT_NOT_THROUGHOUT, made{n: 20_000, marks: []mark{{often: 0.03, lift: 1.9, until: 0.6, then: 0.6}}}},
		{ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY, made{n: 6_000, marks: []mark{{often: 0.999}}}},
		{ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, made{n: 200, marks: []mark{{often: 0.03, lift: 1.2}}}},
		{ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, made{n: 500, marks: []mark{{often: 0.03, lift: 1.25}}}},
		{ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, made{marks: []mark{{often: 0.03}}}},
	}
	for i, tt := range tests {
		t.Run(tt.want.String(), func(t *testing.T) {
			got := lookAt(tt.made.crowd(uint64(20+i)), 1, today).everybody
			if got.verdict != tt.want {
				t.Fatalf("verdict = %v, want %v, by %v", got.verdict, tt.want, got.comparison)
			}
			c := got.comparison
			if set := c.HasReachedShare(); c.HasOthersReachedShare() != set || c.HasDidReachedShare() != set || c.HasRestReachedShare() != set {
				t.Errorf("some shares are set and some aren't: %v", c)
			}
			if c.HasNeededCount() && (got.verdict != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE || c.GetNeededCount() <= c.GetDidCount()) {
				t.Errorf("%d did it and it takes %d, with %v", c.GetDidCount(), c.GetNeededCount(), got.verdict)
			}
			if c.HasExpectedTime() && !c.GetExpectedTime().AsTime().After(today) {
				t.Errorf("an answer is expected at %v, which is over", c.GetExpectedTime().AsTime())
			}
		})
	}
}

// People who take lessons come back because of that. Which lesson it was means nothing.
func lessons(n int) made {
	return made{n: n, marks: []mark{{often: 0.04, lift: 1.6}, {often: 0.2, of: 1}}}
}

func TestOneLessonStandsBesideOthers(t *testing.T) {
	c := lessons(20_000).crowd(10)
	if got := c.compare(1, asActiveUntilThen).sides(width(1), nil).times(); got < 1.15 {
		t.Errorf("beside whoever took any step, those who took one lesson come back %.2f times as often, want at least 1.15: these people prove nothing", got)
	}
	if got := c.compare(1, asManyOfItsKind).sides(width(1), nil).times(); got < 0.95 || got > 1.05 {
		t.Errorf("beside whoever took another lesson they come back %.2f times as often, want about as often", got)
	}
	lesson, one := lookAtIdea(c, 0).everybody, lookAtIdea(c, 1).everybody
	if lesson.verdict != ideasv1.Verdict_VERDICT_HOLDS_UP || lesson.comparison.GetOthersSameKind() ||
		one.verdict != ideasv1.Verdict_VERDICT_ONLY_KEEN || !one.comparison.GetOthersSameKind() {
		t.Errorf("a lesson: %v, and one of them: %v, want that it holds up, and that this one only shows who is keen", lesson, one)
	}
	var others float64
	for _, third := range one.comparison.GetThirds() {
		others += third.GetOthersReachedShare() / 3
	}
	if whole := one.comparison.GetOthersReachedShare(); math.Abs(others-whole) > 0.02 {
		t.Errorf("in the thirds of its time %.3f of the others come back, want about the %.3f of all of it", others, whole)
	}
	// Those who take lessons are read at rates of their own.
	thin := rates{whoever: side{all / 50, all / 50}, did: []side{{all, all}, {all, all}}, ofKind: []side{{all / 2, all / 4}, {}}}
	var lead float64
	const samples = 40
	for seed := range uint64(samples) {
		s := c.sample(thin, 2000+seed).compare(1, asManyOfItsKind).sides(width(1), nil)
		lead += (s.share - s.others) / samples
	}
	want := c.compare(1, asManyOfItsKind).sides(width(1), nil)
	if math.Abs(lead-want.share+want.others) > 0.0075 {
		t.Errorf("in a sample they are %.4f ahead on average, want everybody's %.4f", lead, want.share-want.others)
	}
}

func TestMadeUpLessonsRarelyPass(t *testing.T) {
	m := made{n: 6_000, marks: []mark{{often: 0.2, lift: 1.4}}}
	for i := range mostIdeas - 1 {
		m.marks = append(m.marks, mark{often: []float64{0.05, 0.1, 0.3}[i%3], of: 1})
	}
	var up, down, tried int
	for seed := range uint64(16) {
		c := m.crowd(500 + seed)
		for i := range mostIdeas - 1 {
			tried++
			verdict := lookAtIdea(c, i+1).everybody.verdict
			if verdict == ideasv1.Verdict_VERDICT_HOLDS_UP {
				up++
			}
			if verdict == ideasv1.Verdict_VERDICT_OTHER_WAY {
				down++
			}
		}
	}
	if up > 6 || down > 6 {
		t.Errorf("of %d made-up lessons %d hold up and %d go the other way, want at most 6 each", tried, up, down)
	}
}

// Whoever stays all day for lessons comes back, whichever ones they take. Beside people who stay for something else, one that
// only they take would look good.
func TestALessonForThoseWhoStay(t *testing.T) {
	c := crowd{groups: []group{{}}, narrowed: []uint64{1}, rates: everybody(1)}
	for i := range 4_000 {
		steps, back := []step{click(0), click(minute).ofKind()}, 1 // of 10
		switch part := i % 20; {
		case part == 0:
			steps, back = []step{click(0), click(minute, 0).ofKind(), click(11 * minute), click(22 * minute)}, 4
		case part < 4:
			steps, back = append(steps, click(11*minute), click(22*minute)), 4
		case part < 12:
			steps = []step{click(0), click(minute), click(11 * minute), click(22 * minute)}
		}
		a := arrival{at: today.AddDate(0, 0, -60).Add(time.Duration(i) * time.Minute), reached: i/20%10 < back}
		a.walk(steps, math.MaxUint32, c.narrowed)
		c.arrivals = append(c.arrivals, a)
	}
	if got := lookAtIdea(c, 0).everybody; got.verdict != ideasv1.Verdict_VERDICT_ONLY_KEEN {
		t.Errorf("%v, want that it only shows who is keen", got)
	}
}

// Whoever does something as they leave is less keen than the others at that moment.
func TestTheLastThingOfADay(t *testing.T) {
	const (
		holds  = ideasv1.Verdict_VERDICT_HOLDS_UP
		keen   = ideasv1.Verdict_VERDICT_ONLY_KEEN
		same   = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
		unsure = ideasv1.Verdict_VERDICT_CANNOT_TELL
	)
	tests := []struct {
		name string
		lift float64
		want []ideasv1.Verdict
	}{
		{"it means nothing", 0, []ideasv1.Verdict{same, keen}},
		{"it brings them back as often as the keener ones", 1.5, []ideasv1.Verdict{unsure}},
		{"it brings them back more often than those", 2.2, []ideasv1.Verdict{holds}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for seed := range uint64(5) {
				c := made{n: 20_000, marks: []mark{{often: 0.2, lift: tt.lift, last: true}}}.crowd(700 + seed)
				got := lookAt(c, 1, today).everybody
				if !slices.Contains(tt.want, got.verdict) {
					t.Errorf("verdict = %v, want one of %v, by %v", got.verdict, tt.want, got.comparison)
				}
				for _, s := range got.comparison.GetSystems() {
					if tt.lift == 1.5 && s.GetVerdict() != unsure {
						t.Errorf("%s: %v, want %v", s.GetSystem(), s.GetVerdict(), unsure)
					}
				}
			}
		})
	}
}

// Keen people do more in the same time, so over the whole day those who did anything at all are a little ahead. With enough
// people that is clear, and it still means nothing.
func TestAnythingAtAllInABigProject(t *testing.T) {
	for seed := range uint64(5) {
		c := made{n: 40_000, marks: []mark{{often: 0.02}}}.crowd(800 + seed)
		if day := c.compare(0, asActiveAllDay).sides(width(1), nil).signs(); !day.ahead {
			t.Errorf("over the whole day they aren't clearly ahead: %+v. These people prove nothing", day)
		}
		if got := lookAt(c, 1, today).everybody; got.verdict != ideasv1.Verdict_VERDICT_ONLY_KEEN {
			t.Errorf("verdict = %v, want that it only shows who is keen, by %v", got.verdict, got.comparison)
		}
	}
}

func TestTogether(t *testing.T) {
	// each is so many hundreds who did it and as many others, with how many in 100 of either reached the outcome.
	each := func(hundreds, did, others float64) cells {
		part := func(share float64) side { return side{hundreds * share, hundreds * (100 - share)} }
		return cells{of: []cell{{did: part(did), others: part(others), sure: enoughOthers}}, did: side{all, all}, others: side{all, all}}
	}
	view := func(did, others float64) cells { return each(100, did, others) }
	tests := []struct {
		name  string
		views []cells // at that moment, and over the whole day
		want  signs
	}{
		{"both show a lead", []cells{view(42, 30), view(42, 28)}, signs{enough: true, ahead: true}},
		{"both show a small one", []cells{view(42, 37), view(42, 36)}, signs{enough: true, ahead: true}},
		{"only the whole day does", []cells{view(42, 41), view(42, 27)}, signs{enough: true, torn: true}},
		{"it does, and at the moment they are behind", []cells{view(35, 41), view(35, 27)}, signs{enough: true, torn: true}},
		{"it does, but not clearly", []cells{view(42, 41), each(1, 42, 33)}, signs{enough: true}},
		{"the whole day shows a small one", []cells{view(42, 41), view(42, 37)}, signs{enough: true, ruledOut: true}},
		{"it does, and not clearly", []cells{view(42, 41), each(1, 42, 38)}, signs{enough: true, ruledOut: true}},
		{"only the moment does", []cells{view(42, 27), view(42, 41)}, signs{enough: true, ruledOut: true}},
		{"the moment shows a small one, and the whole day isn't clear", []cells{view(42, 37), each(1, 42, 38)}, signs{enough: true}},
		{"both show that they are behind", []cells{view(30, 41), view(30, 42)}, signs{enough: true, behind: true, ruledOut: true}},
		{"there is no whole day", []cells{view(42, 41)}, signs{enough: true, ruledOut: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := together(tt.views, width(1), nil); got != tt.want {
				t.Errorf("%+v, want %+v", got, tt.want)
			}
		})
	}
}

// A filter that nearly everybody's event passes leaves nobody else of its kind.
func TestAFilterThatLeavesNobody(t *testing.T) {
	c := made{n: 6_000, marks: []mark{{often: 0.05, lift: 1.5}, {often: 0.98, of: 1}}}.crowd(11)
	if got := lookAtIdea(c, 1).everybody; got.verdict != ideasv1.Verdict_VERDICT_HOLDS_UP || got.comparison.GetOthersSameKind() {
		t.Errorf("%v, want it to hold up beside whoever took any step", got)
	}
}

// Each night gives luck another chance, so after an idea's first test the ranges are wider.
func TestTheNextTestTakesMore(t *testing.T) {
	ask := func(c crowd, again bool) finding {
		return look(c, asked{tries: 1, again: again, comesBack: true, written: today}, today.AddDate(0, 0, -14)).everybody
	}
	tests := []struct {
		name string
		made made
		want ideasv1.Verdict
	}{
		{"a real effect", made{n: 700, marks: []mark{{often: 0.03, lift: 1.3}}}, ideasv1.Verdict_VERDICT_HOLDS_UP},
		// The range at the moment is narrow enough either way, and the one over the whole day decides.
		{"the last thing of a day", made{n: 500, marks: []mark{{often: 0.2, lift: 1.25, last: true}}}, ideasv1.Verdict_VERDICT_CANNOT_TELL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var first, next int
			for seed := range uint64(40) {
				c := tt.made.crowd(300 + seed)
				if ask(c, false).verdict == tt.want {
					first++
				}
				if ask(c, true).verdict == tt.want {
					next++
				}
			}
			t.Logf("%d at the first test, %d at a later one", first, next)
			if next == 0 || first < next+5 {
				t.Errorf("of 40 crowds, %v is said of %d at the first test and of %d at a later one, want fewer", tt.want, first, next)
			}
		})
	}
	// Before the first test it takes as many as after it, since the answer comes later.
	c := made{n: 500, marks: []mark{{often: 0.03, lift: 1.25}}}.crowd(27)
	if first, next := ask(c, false).comparison, ask(c, true).comparison; first.GetNeededCount() == 0 || first.GetNeededCount() != next.GetNeededCount() {
		t.Errorf("it takes %d by the first test and %d by the next, want the same", first.GetNeededCount(), next.GetNeededCount())
	}
}

func TestNobodyCame(t *testing.T) {
	got := lookAt(made{marks: []mark{{often: 0.03}}}.crowd(1), 1, today)
	if want := (ideasv1.Comparison_builder{DidCount: proto.Int64(0)}).Build(); !proto.Equal(got.everybody.comparison, want) {
		t.Errorf("comparison = %v, want %v", got.everybody.comparison, want)
	}
	if got.later.comparison != nil || got.earlier.comparison != nil {
		t.Errorf("nobody came later or earlier, but they are compared: %v, %v", got.later.comparison, got.earlier.comparison)
	}
}

// Where more than half reach an outcome anyway, what counts is who doesn't.
func TestOfWhomItIsATenth(t *testing.T) {
	tests := []struct {
		name string
		s    sides
		want signs
	}{
		{"30 against 25 in 100", sides{did: 100, alike: 100, share: 0.30, others: 0.25, low: 0.02, high: 0.08}, signs{enough: true, ahead: true}},
		{"26 against 25", sides{did: 100, alike: 100, share: 0.26, others: 0.25, low: 0.005, high: 0.015}, signs{enough: true, ruledOut: true}},
		{"80 against 75", sides{did: 100, alike: 100, share: 0.80, others: 0.75, low: 0.02, high: 0.08}, signs{enough: true, ahead: true}},
		{"76 against 75", sides{did: 100, alike: 100, share: 0.76, others: 0.75, low: 0.005, high: 0.015}, signs{enough: true, ruledOut: true}},
		{"20 against 25", sides{did: 100, alike: 100, share: 0.20, others: 0.25, low: -0.08, high: -0.02}, signs{enough: true, behind: true, ruledOut: true}},
		{"27 against 25, and 29 at most", sides{did: 100, alike: 100, share: 0.27, others: 0.25, low: -0.01, high: 0.04}, signs{enough: true, ruledOut: true}},
		{"24 against 25", sides{did: 100, alike: 100, share: 0.24, others: 0.25, low: -0.015, high: -0.005}, signs{enough: true, ruledOut: true}},
		{"30 against 25, and nobody knows", sides{did: 100, alike: 100, share: 0.30, others: 0.25, low: -0.05, high: 0.15}, signs{enough: true}},
		{"32 against 25, and nobody knows", sides{did: 100, alike: 100, share: 0.32, others: 0.25, low: -0.03, high: 0.17}, signs{enough: true, far: true}},
		{"82 against 75", sides{did: 100, alike: 100, share: 0.82, others: 0.75, low: 0.02, high: 0.12}, signs{enough: true, ahead: true, far: true}},
		{"29 have others like them", sides{did: 40, alike: 29, share: 0.30, others: 0.25, low: 0.02, high: 0.08}, signs{}},
		{"under half have", sides{did: 100, alike: 49, share: 0.30, others: 0.25, low: 0.02, high: 0.08}, signs{}},
	}
	for _, tt := range tests {
		if got := tt.s.signs(); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// As many as it says have to be enough to tell a quarter more from nothing.
func TestTheNumberItTakes(t *testing.T) {
	tests := []struct {
		name      string
		made      made
		idea      int
		comesBack bool
	}{
		{"coming back", made{n: 400, marks: []mark{{often: 0.03, lift: 1.2}}}, 0, true},
		// 1 in 10 reach it, and only some of those who don't are read, whether they did it or not.
		{"something that few reach", made{n: 6_000, stays: 0.1, alike: true, marks: []mark{{often: 0.01}}}, 0, false},
		{"beside others of its kind", made{n: 600, marks: []mark{{often: 0.1, lift: 1.5}, {often: 0.2, lift: 1.2, of: 1}}}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			says := func(m made, seed uint64) finding {
				return look(m.crowd(seed).read(1, seed), asked{idea: tt.idea, tries: 1, again: true, comesBack: tt.comesBack, written: today}, today).everybody
			}
			const small, big = 10, 20
			var times float64
			var asked int
			for seed := uint64(50); asked < small; seed++ {
				got := says(tt.made, seed)
				if got.verdict != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE { // by luck
					if seed == 100 {
						t.Fatalf("%d are mostly enough already: %v by %v", tt.made.n, got.verdict, got.comparison)
					}
					continue
				}
				if !got.comparison.HasNeededCount() {
					t.Fatalf("no number is enough: %v", got.comparison)
				}
				asked++
				times += float64(got.comparison.GetNeededCount()) / float64(got.comparison.GetDidCount()) / small
			}
			enough := tt.made
			enough.n = int(1.1 * times * float64(enough.n))
			var unclear int
			for seed := range uint64(big) {
				if says(enough, 60+seed).verdict == ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
					unclear++
				}
			}
			t.Logf("%.1f times as many: %d of %d crowds of %d need more", times, unclear, big, enough.n)
			if unclear > 1 {
				t.Errorf("with %d of them, which should be enough, %d of %d crowds need more", enough.n, unclear, big)
			}
		})
	}
}

func TestTakes(t *testing.T) {
	// 10 in 100 of both reached it. The range is 0.0391 wide, and would have to be 0.025.
	plenty := side{all * all, all * all}
	one := func(did side) cells {
		return cells{of: []cell{{did: side{100, 900}, others: side{1_000, 9_000}, sure: enoughOthers}}, did: did, others: plenty}
	}
	tests := []struct {
		name  string
		views []cells
		want  float64
	}{
		{"all are read, however many come", []cells{one(plenty)}, 2.44},
		{"no more are read of those who did it and didn't reach it", []cells{one(side{all * all, all})}, 2.86},
		{"nor of those who did it and reached it", []cells{one(side{all, all})}, 0},
		{"the wider range decides", []cells{one(plenty), one(side{all, all})}, 0},
	}
	for _, tt := range tests {
		if got := takes(width(1), tt.views...); math.Abs(got-tt.want) > 0.03*tt.want {
			t.Errorf("%s: %.2f times as many, want %.2f", tt.name, got, tt.want)
		}
	}
}

// However rare something and its outcome are, however late the idea came, and however late in their day people do it, pug
// reads enough people for an answer. The same goes for one that stands beside others of its kind.
func TestEveryIdeaCanGetAnAnswer(t *testing.T) {
	const came = 1e10
	for _, tries := range []int{1, 40, 200} {
		z := wider * width(tries)
		for _, share := range []float64{0.001, 0.01, 0.1, 0.5, 0.95} {
			of := func(n float64) side { return side{n * share, n * (1 - share)} }
			n := counted{came: of(came), did: []side{of(1_000)}, ofKind: []side{of(came / 1_000)}}
			c := crowd{narrowed: []uint64{1}}
			c.rates = sampling(n, []int{tries}, c.narrowed)
			for as, others := range map[activity]side{asActiveUntilThen: n.came, asManyOfItsKind: n.ofKind[0]} {
				at := c.othersAt(0, as)
				// Only an eighth of the others had been as active.
				late := cells{of: []cell{{did: n.did[0], others: others.read(at).by(side{0.125, 0.125}), sure: enoughOthers}}, did: c.didAt(0), others: at}
				if takes(z, late) == 0 {
					t.Errorf("the idea number %d for something that %v of all reach never gets an answer beside others who are %v", tries, share, as)
				}
			}
			if p := (pace{came: n.came.read(c.rates.whoever), rates: c.rates.whoever}); takes(z, p.likely(1, mostWhoDid(tries))) == 0 {
				t.Errorf("before anybody did it, the idea number %d for something that %v of all reach has no number", tries, share)
			}
		}
	}
}

func TestNumberBeforeAnybodyDidIt(t *testing.T) {
	// About 0.113 of them reach it, so it takes about 64 times 2.744 squared times 0.887 / 0.113.
	c := made{n: 2_000, stays: 0.1, alike: true, marks: []mark{{often: 0}}}.crowd(70)
	got := lookAt(c, 1, today).everybody.comparison
	if n := got.GetNeededCount(); n < 3_200 || n > 4_800 {
		t.Errorf("needed_count = %d, want about 3,800", n)
	}
	if got.HasExpectedTime() {
		t.Errorf("nobody does it, and an answer is expected at %v", got.GetExpectedTime().AsTime())
	}
	few := made{n: 60, stays: 0.05, alike: true, marks: []mark{{often: 0.03}}}.crowd(71)
	if got := lookAt(few, 1, today).everybody.comparison; got.HasNeededCount() {
		t.Errorf("hardly anybody came back, and it takes %d", got.GetNeededCount())
	}
}

// Many did it, and nobody else had been as active as they. How many more it takes then can't be told.
func TestNoNumberThatIsReachedAlready(t *testing.T) {
	c := crowd{groups: []group{{month: "2026-05"}}, rates: everybody(1)}
	for i := range 2_000 {
		a := arrival{reached: i%4 < 2, at: today.AddDate(0, 0, -30)}
		if i%2 == 0 {
			a.walk([]step{click(0), click(second), click(2*second, 0)}, math.MaxUint32, nil)
		} else {
			a.walk([]step{click(0)}, math.MaxUint32, nil)
		}
		c.arrivals = append(c.arrivals, a)
	}
	got := lookAt(c, 1, today).everybody
	if got.verdict != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE || got.comparison.GetDidCount() != 1_000 || got.comparison.HasNeededCount() {
		t.Errorf("%v by %v, want that it needs more than 1,000 people, and no number", got.verdict, got.comparison)
	}
}

func TestAMonthInWhichFewDidIt(t *testing.T) {
	c := crowd{groups: []group{{month: "2026-03"}, {month: "2026-04"}}, rates: everybody(1)}
	for i := range 80 {
		a := arrival{group: i % 2, reached: i%8 < 4}
		if i < 19 { // 10 in March and 9 in April
			a.walk([]step{click(0, 0)}, math.MaxUint32, nil)
		} else {
			a.walk([]step{click(0)}, math.MaxUint32, nil)
		}
		c.arrivals = append(c.arrivals, a)
	}
	got := c.months(c.compare(0, asActiveUntilThen), width(1))
	if len(got) != 1 || got[0].GetMonth() != "2026-03" {
		t.Errorf("months = %v, want only March, in which 10 did it", got)
	}
}

func TestNoDateBeyondAYear(t *testing.T) {
	since := today.Add(-104 * day)
	for _, tt := range []struct {
		name      string
		perDay    float64
		comesBack bool
		want      time.Time
	}{
		{"soon", 4, false, since.Add(100 * day)},
		{"soon, and then two weeks to come back", 4, true, since.Add(114 * day)},
		{"just within a year", 1.1, false, since.Add(time.Duration(400 / 1.1 * float64(day)))},
		{"the last two weeks of a year are too late to come back", 1.1, true, time.Time{}},
		{"not within a year", 1, false, time.Time{}},
		{"never", 0, false, time.Time{}},
	} {
		if got := (pace{since: since, perDay: tt.perDay}).when(400, tt.comesBack); got.Sub(tt.want).Abs() > time.Second {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestRoundUp(t *testing.T) {
	for n, want := range map[float64]int64{7: 7, 64: 64, 99.2: 100, 400: 400, 401: 410, 3_312: 3_400, 12_345: 13_000} {
		if got := roundUp(n); got != want {
			t.Errorf("roundUp(%v) = %d, want %d", n, got, want)
		}
	}
}

func TestMonthsThirdsAndSystems(t *testing.T) {
	c := made{n: 20_000, marks: []mark{{often: 0.03, lift: 1.5}}}.crowd(80)
	got := lookAt(c, 1, today).everybody.comparison
	var months []string
	for _, m := range got.GetMonths() {
		months = append(months, m.GetMonth())
		if m.GetReachedShare() <= m.GetOthersReachedShare() {
			t.Errorf("%s: %.3f against %.3f, want ahead", m.GetMonth(), m.GetReachedShare(), m.GetOthersReachedShare())
		}
	}
	if want := []string{"2026-03", "2026-04", "2026-05"}; !slices.Equal(months, want) {
		t.Errorf("months = %v, want %v", months, want)
	}
	if len(got.GetThirds()) != 3 {
		t.Fatalf("%d thirds, want 3", len(got.GetThirds()))
	}
	for i, third := range got.GetThirds() {
		start, end := third.GetStartTime().AsTime(), third.GetEndTime().AsTime()
		if days := end.Sub(start).Hours() / 24; days < 25 || days > 35 {
			t.Errorf("third %d takes %.0f days, want about 30", i, days)
		}
		if i > 0 && !start.After(got.GetThirds()[i-1].GetEndTime().AsTime()) {
			t.Errorf("third %d starts before the one before it ends", i)
		}
	}
	systems := got.GetSystems()
	if len(systems) != 2 || systems[0].GetSystem() != "Android" || systems[1].GetSystem() != "iOS" {
		t.Fatalf("systems = %v, want Android, where most are, and iOS", systems)
	}
	for _, s := range systems {
		if s.GetVerdict() != ideasv1.Verdict_VERDICT_HOLDS_UP {
			t.Errorf("%s: %v, want holds up", s.GetSystem(), s.GetVerdict())
		}
	}
}

// Whoever has a project's public key can send a system of its own with each event. That mustn't take a server's memory.
func TestASystemForEachPerson(t *testing.T) {
	c := made{n: 30_000, marks: []mark{{often: 0.03, lift: 1.5}}}.crowd(81)
	for i := range c.arrivals {
		if i%3 == 0 {
			c.arrivals[i].group = len(c.groups)
			c.groups = append(c.groups, group{month: "2026-03", system: fmt.Sprint("made up ", i)})
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := lookAt(c, 1, today).everybody
	runtime.ReadMemStats(&after)
	if got.verdict != ideasv1.Verdict_VERDICT_HOLDS_UP {
		t.Errorf("verdict = %v, want it to hold up among the others", got.verdict)
	}
	if systems := got.comparison.GetSystems(); len(systems) != 10 || systems[0].GetSystem() != "Android" || systems[1].GetSystem() != "iOS" {
		t.Errorf("systems = %v, want 10, with the two on which most did it first", systems)
	}
	if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 100 {
		t.Errorf("one look took %d MB", mb)
	}
}

// An event that is new in an app is tested from its first day on. Whoever came before could not do it.
func TestAnIdeaStartsWithItsFirstDay(t *testing.T) {
	// Until April 15 people came back twice as often, and nobody could do it yet.
	early := made{n: 5_000, stays: 0.6, alike: true, days: 45, marks: []mark{{}}}.crowd(90)
	late := made{n: 5_000, stays: 0.3, alike: true, from: time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC), days: 45, marks: []mark{{often: 0.05}}}.crowd(91)
	groups := len(early.groups)
	for _, a := range late.arrivals {
		a.group += groups
		early.arrivals = append(early.arrivals, a)
	}
	early.groups = append(early.groups, late.groups...)
	got := lookAt(early, 1, today).everybody
	if share := got.comparison.GetRestReachedShare(); math.Abs(share-0.34) > 0.05 {
		t.Errorf("%.2f of those who didn't do it came back, want the 0.34 of those who could have", share)
	}
}

// Those who have nobody like them count at first sight, and in no comparison.
func TestFirstSightHasEverybodyWhoDidIt(t *testing.T) {
	c := crowd{groups: []group{{system: "Android"}, {system: "iOS"}}, narrowed: make([]uint64, 1), rates: everybody(1)}
	add := func(n, back, group int, steps ...step) {
		for i := range n {
			a := arrival{at: today.AddDate(0, 0, -60).Add(time.Duration(i) * time.Second), group: group, reached: i%10 < back}
			a.walk(steps, math.MaxUint32, c.narrowed)
			c.arrivals = append(c.arrivals, a)
		}
	}
	add(1_000, 3, 0, click(0), click(minute, 0))
	add(1_000, 2, 0, click(0), click(minute))
	add(1_000, 9, 1, click(0), click(minute, 0)) // on a system where everybody does it
	slices.SortStableFunc(c.arrivals, func(a, b arrival) int { return a.at.Compare(b.at) })
	got := lookAt(c, 1, today).everybody.comparison
	if did, reached, rest := got.GetDidReachedShare(), got.GetReachedShare(), got.GetRestReachedShare(); math.Abs(did-0.6) > 0.001 || math.Abs(reached-0.3) > 0.001 || math.Abs(rest-0.2) > 0.001 {
		t.Errorf("%.3f of all who did it came back, %.3f of those with others like them and %.3f of the rest, want 0.6, 0.3 and 0.2", did, reached, rest)
	}
}

func TestUsualStep(t *testing.T) {
	// visit is somebody who took these steps and reached the outcome after them, or not.
	visits := func(n int, reached bool, steps ...step) []arrival {
		a := arrival{reached: reached, at: today.AddDate(0, 0, -30)}
		a.walk(steps, math.MaxUint32, []uint64{1})
		var out []arrival
		for range n {
			out = append(out, a)
		}
		return out
	}
	some, other := func(ms uint32) step { return page(ms, 0).ofKind() }, func(ms uint32) step { return page(ms).ofKind() }
	did, never, landed := []step{other(0), some(second)}, []step{other(0), other(second)}, []step{some(0), other(second)}
	tests := []struct {
		name   string
		visits [][]arrival
		rate   float64 // at which they were read
		want   bool
	}{
		{"8 in 10 had opened the page", [][]arrival{visits(80, true, did...), visits(20, true, never...), visits(500, false, never...)}, all, true},
		{"8 in 10 of a sample, whose numbers have to be rounded", [][]arrival{visits(80, true, did...), visits(20, true, never...)}, 3_000, true},
		{"7 in 10 had", [][]arrival{visits(70, true, did...), visits(30, true, never...), visits(500, false, never...)}, all, false},
		{"who landed on it doesn't count", [][]arrival{visits(80, true, did...), visits(20, true, never...), visits(900, true, landed...)}, all, true},
		{"4 of 4 are too few to say", [][]arrival{visits(4, true, did...), visits(500, false, never...)}, all, false},
	}
	for _, tt := range tests {
		read := side{tt.rate, tt.rate}
		c := crowd{groups: []group{{month: "2026-05"}}, narrowed: []uint64{1}, rates: rates{whoever: read, did: []side{read}, ofKind: []side{read}}}
		for _, v := range tt.visits {
			c.arrivals = append(c.arrivals, v...)
		}
		if got := look(c, asked{tries: 1, written: today}, today).usualStep; got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
		if look(c, asked{tries: 1, written: today, comesBack: true}, today).usualStep {
			t.Errorf("%s: a step on the way to coming back", tt.name)
		}
	}
}

// Somebody may have made a goal of what held up once, so pug has to know it however long ago that was.
func TestWhatHeldUpOnce(t *testing.T) {
	const (
		holds    = ideasv1.Verdict_VERDICT_HOLDS_UP
		keen     = ideasv1.Verdict_VERDICT_ONLY_KEEN
		same     = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
		everyone = ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY
		more     = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
		stopped  = ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP
		unsure   = ideasv1.Verdict_VERDICT_CANNOT_TELL
	)
	tests := []struct {
		name  string
		found []ideasv1.Verdict // night after night
		want  ideasv1.Verdict
		held  bool
	}{
		{"it never did", []ideasv1.Verdict{more, keen}, keen, false},
		{"it does", []ideasv1.Verdict{more, holds}, holds, true},
		{"it isn't clear any more", []ideasv1.Verdict{holds, more}, holds, true},
		{"pug can't tell any more", []ideasv1.Verdict{holds, unsure}, unsure, true},
		{"pug couldn't tell for a while", []ideasv1.Verdict{holds, unsure, holds}, holds, true},
		{"pug couldn't tell, and then it was only keen", []ideasv1.Verdict{holds, unsure, more, keen}, stopped, true},
		{"almost everybody did it, and then it made no difference", []ideasv1.Verdict{holds, everyone, same}, stopped, true},
		{"it stopped, and pug can't tell now", []ideasv1.Verdict{holds, keen, unsure}, unsure, true},
		{"pug could never tell, and then it was only keen", []ideasv1.Verdict{unsure, keen}, keen, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := &ideasv1.IdeaTest{}
			for i, v := range tt.found {
				got = settle(got, found{everybody: finding{verdict: v, comparison: &ideasv1.Comparison{}}, later: finding{verdict: more}}, today.AddDate(0, 0, i))
			}
			if got.GetVerdict() != tt.want || got.GetHeldUp() != tt.held {
				t.Errorf("%v, held up once: %v, want %v and %v", got.GetVerdict(), got.GetHeldUp(), tt.want, tt.held)
			}
		})
	}
}

func TestSettle(t *testing.T) {
	const (
		holds    = ideasv1.Verdict_VERDICT_HOLDS_UP
		keen     = ideasv1.Verdict_VERDICT_ONLY_KEEN
		same     = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
		other    = ideasv1.Verdict_VERDICT_OTHER_WAY
		partly   = ideasv1.Verdict_VERDICT_NOT_THROUGHOUT
		everyone = ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY
		more     = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
		stopped  = ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP
		unsure   = ideasv1.Verdict_VERDICT_CANNOT_TELL
	)
	then, now := today.AddDate(0, 0, -1), today
	// Each comparison is known by how many did it.
	numbers := func(did int64) *ideasv1.Comparison { return ideasv1.Comparison_builder{DidCount: &did}.Build() }
	const old, oldEarlier, everybody, later, earlier = 1, 2, 3, 4, 5
	tests := []struct {
		name string
		// stored is the verdict there is, 0 for none, and decided whether it is the later people's.
		stored  ideasv1.Verdict
		decided bool
		// what the test finds of everybody, of who came later, and of who came earlier. 0 is that nobody did
		everybody, later, earlier ideasv1.Verdict

		want        ideasv1.Verdict
		numbers     int64
		wantEarlier int64 // 0: unset, -1: set, with nobody in it
		wantLater   bool
	}{
		{"the first test", 0, false, holds, more, holds, holds, everybody, 0, true},
		{"the first test, and too few", 0, false, more, more, more, more, everybody, 0, true},
		{"nobody came since", 0, false, holds, 0, holds, holds, everybody, 0, false},
		{"still too few", more, false, more, more, more, more, everybody, 0, true},
		{"enough at last", more, false, keen, more, keen, keen, everybody, 0, true},
		{"the same again", holds, false, holds, more, holds, holds, everybody, 0, true},
		{"not clear any more", holds, false, more, more, more, holds, old, 0, true},
		{"not clear any more, whatever it was", other, false, more, more, more, other, old, 0, true},
		{"it held up, and not in one third now", holds, false, partly, more, holds, holds, old, 0, true},
		{"it wasn't an answer yet, and isn't ahead in one third", more, false, partly, more, partly, partly, everybody, 0, true},
		{"it held up, and is only keen now", holds, false, keen, more, keen, stopped, everybody, 0, true},
		{"it held up, and makes no difference now", holds, false, same, more, same, stopped, everybody, 0, true},
		{"it held up, and goes the other way now", holds, false, other, more, other, stopped, everybody, 0, true},
		{"it held up, and almost everybody does it now", holds, false, everyone, more, everyone, everyone, everybody, 0, true},
		{"it held up, and pug can't tell now", holds, false, unsure, more, unsure, unsure, everybody, 0, true},
		{"pug couldn't tell, and it holds up now", unsure, false, holds, more, holds, holds, everybody, 0, true},
		{"pug couldn't tell, and it's only keen now", unsure, false, keen, more, keen, keen, everybody, 0, true},
		{"pug couldn't tell, and it isn't clear now", unsure, false, more, more, more, unsure, old, 0, true},
		{"it was only keen, and pug can't tell now", keen, false, unsure, more, unsure, unsure, everybody, 0, true},
		{"it was only keen, and holds up now", keen, false, holds, more, holds, holds, everybody, 0, true},
		{"it stopped, and not in one third now", stopped, false, partly, more, partly, stopped, old, 0, true},
		{"it stopped, and is still only keen", stopped, false, keen, more, keen, stopped, everybody, 0, true},
		{"it stopped, and holds up again", stopped, false, holds, more, holds, holds, everybody, 0, true},

		{"those who came since agree", holds, false, holds, holds, holds, holds, later, earlier, false},
		{"those who came since don't", holds, false, holds, same, holds, stopped, later, earlier, false},
		{"they say so at once, and it held up before", 0, false, more, same, holds, stopped, later, earlier, false},
		{"they say so at once, and it never held up", 0, false, more, same, more, same, later, earlier, false},
		{"those who came since aren't ahead in one third", holds, false, holds, partly, holds, holds, everybody, 0, true},
		{"nobody came before it was written", 0, false, holds, holds, 0, holds, later, -1, false},

		{"they have decided, and say it again", same, true, holds, same, holds, same, later, earlier, false},
		{"they have decided, and everybody has no say any more", same, true, holds, more, holds, same, old, oldEarlier, true},
		{"they have decided, and those from before are out of sight", same, true, same, same, 0, same, later, oldEarlier, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before *ideasv1.IdeaTest
			if tt.stored != 0 {
				before = ideasv1.IdeaTest_builder{
					Verdict: &tt.stored, Comparison: numbers(old), ComparisonTime: timestamppb.New(then), TestTime: timestamppb.New(then),
				}.Build()
				before.SetHeldUp(tt.stored == holds || tt.stored == stopped)
				if tt.decided {
					before.SetEarlierComparison(numbers(oldEarlier))
				}
			}
			find := func(v ideasv1.Verdict, did int64) finding {
				if v == 0 {
					return finding{verdict: more}
				}
				return finding{verdict: v, comparison: numbers(did)}
			}
			got := settle(before, found{everybody: find(tt.everybody, everybody), later: find(tt.later, later), earlier: find(tt.earlier, earlier), usualStep: true}, now)
			if got.GetVerdict() != tt.want || got.GetComparison().GetDidCount() != tt.numbers {
				t.Errorf("%v with the numbers of %d, want %v with those of %d", got.GetVerdict(), got.GetComparison().GetDidCount(), tt.want, tt.numbers)
			}
			from := now
			if tt.numbers == old {
				from = then
			}
			if !got.GetComparisonTime().AsTime().Equal(from) || !got.GetTestTime().AsTime().Equal(now) {
				t.Errorf("tested at %v with numbers from %v, want %v and %v", got.GetTestTime().AsTime(), got.GetComparisonTime().AsTime(), now, from)
			}
			if got.HasEarlierComparison() != (tt.wantEarlier != 0) || got.GetEarlierComparison().GetDidCount() != max(0, tt.wantEarlier) {
				t.Errorf("earlier_comparison = %v, want that of %d", got.GetEarlierComparison(), tt.wantEarlier)
			}
			if got.HasLaterComparison() != tt.wantLater {
				t.Errorf("later_comparison = %v, want it set: %v", got.GetLaterComparison(), tt.wantLater)
			}
			if !got.GetUsualStep() {
				t.Error("usual_step isn't what the test found")
			}
		})
	}
}
