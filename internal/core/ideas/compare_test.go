package ideas

import (
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
)

// times is how many times as often those who did it reached the outcome as the others.
func (s sides) times() float64 { return s.share / s.others }

// taken is so many steps of the first kind. The one at did is the first idea, if they take so many.
func taken(steps, did int) []step {
	var out []step
	for i := range steps {
		s := click(uint32(i) * second)
		if i == did {
			s = click(uint32(i)*second, 0)
		}
		out = append(out, s.ofKind())
	}
	return out
}

// Every second one is in another group.
func TestSides(t *testing.T) {
	const n = 40
	tests := []struct {
		name  string
		as    activity
		steps func(i int) []step
		// how many did it, how many chances the others had to do it, and how many the others are
		did, others, people float64
	}{
		{"nobody stands on both sides of a state", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2, n / 2},
		{"who does it later is one of the others until then", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0), click(second, 0)}
		}, n, n / 2, n / 2},
		{"each step before it is a chance, also where several are alike", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return taken(13, 12) // the third of those after ten
			}
			return taken(14, 14)
		}, n / 2, 2*n/2 + 4*n/2, n},
		{"so is each in the states before that", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return taken(13, 12)
			}
			return taken(17, 16) // five steps where the first ones did it, and one where these did
		}, n, 2*n/2 + 5*n/2 + n/2, n + n/2},
		{"who landed on it is on neither side", asActiveUntilThen, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0, 0), page(second, 0)}
			case 2, 3:
				return []step{page(0), click(second, 0)}
			}
			return []step{page(0), click(second)}
		}, n / 4, n / 2, n / 2},
		{"landing is no chance", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{page(0), click(second)}
		}, n / 2, 0, 0},
		{"over the day, only who never did it", asActiveAllDay, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0), click(second, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2, n / 2},
		{"over the day, each step is a chance", asActiveAllDay, func(i int) []step {
			if i%4 < 2 {
				return taken(5, 1)
			}
			return taken(3, 3)
		}, n / 2, 3 * n / 2, n / 2},
		{"over the day, landing is none, so who only landed had none", asActiveAllDay, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0), click(second, 0)}
			case 2, 3:
				return []step{page(0), click(second), click(2 * second)}
			}
			return []step{page(0)}
		}, n / 4, 2 * n / 4, 3 * n / 4},
		{"doing it makes nobody's day longer", asActiveAllDay, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0), click(11*minute, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2, n / 2},
		{"beside what came by itself, whoever took no step for as long", asLongAway, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0), click(60*minute, 0).passive()}
			case 2, 3: // it hadn't come yet
				return []step{page(0), click(180*minute, 0).passive()}
			case 4, 5: // they were back by then
				return []step{page(0), click(59 * minute)}
			}
			return []step{page(0)}
		}, n / 2, n/4 + 2*n/4, 3 * n / 4},
		{"for as long as they did on average, when it came after about as long", asLongAway, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0), click(50*minute, 0).passive()}
			case 2, 3:
				return []step{page(0), click(60*minute, 0).passive()}
			case 4, 5:
				return []step{page(0), click(54 * minute)}
			}
			return []step{page(0), click(56 * minute)}
		}, n / 2, n / 4, n / 4},
		{"however many steps they took there, and only if they had been as active", asLongAway, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return append(taken(13, 13), click(60*minute, 0).passive())
			case 2, 3:
				return taken(14, 14)
			}
			return taken(5, 5)
		}, n / 4, n / 4, n / 4},
		{"over the day, each of them counts once, also who only landed", onceAllDay, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0), click(60*minute, 0).passive()}
			case 2, 3:
				return []step{page(0), click(second), click(2 * second)}
			}
			return []step{page(0)}
		}, n / 4, 3 * n / 4, 3 * n / 4},
		{"only within a group", asActiveUntilThen, func(i int) []step {
			if i%4 == 0 {
				return []step{click(0, 0)}
			}
			return []step{click(0)}
		}, n / 4, n / 4, n / 4},
		{"beside others of its kind, after as many of them", asManyOfItsKind, func(i int) []step {
			switch i % 8 {
			case 0, 1: // the second one is it
				return []step{click(0).ofKind(), click(second, 0).ofKind()}
			case 2, 3: // the second one is another
				return []step{click(0).ofKind(), click(second).ofKind()}
			case 4, 5: // there is no second one
				return []step{click(0).ofKind(), click(second)}
			}
			return []step{click(0), click(second)}
		}, n / 4, n / 4, n / 4},
		{"who does it later is beside it until then", asManyOfItsKind, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0).ofKind(), click(second, 0).ofKind()}
		}, n, n / 2, n / 2},
		{"each of its kind before it is a chance, also where several are alike", asManyOfItsKind, func(i int) []step {
			if i%4 < 2 {
				return append(taken(13, 12), click(minute))
			}
			return append(taken(14, 14), click(minute))
		}, n / 2, 2*n/2 + 4*n/2, n},
		{"from a hundred on, all are alike", asManyOfItsKind, func(i int) []step {
			if i%4 < 2 {
				return taken(151, 150)
			}
			return taken(120, 120)
		}, n / 2, 50*n/2 + 20*n/2, n},
		{"over the day, only who did something else of its kind", itsKindAllDay, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{click(0).ofKind(), click(second, 0).ofKind()}
			case 2, 3: // two chances, in three steps
				return []step{click(0).ofKind(), click(second), click(2 * second).ofKind()}
			}
			return []step{click(0)}
		}, n / 4, 2 * n / 4, n / 4},
		{"at first sight, everybody of every group", howeverActive, func(i int) []step {
			if i%4 == 0 {
				return []step{click(0), click(second), click(11*minute, 0)}
			}
			return []step{click(0)}
		}, n / 4, 3 * n / 4, 3 * n / 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := crowd{groups: []group{{month: "2026-03"}, {month: "2026-04"}}, narrowed: []uint64{1}, rates: everybody(1)}
			for i := range n {
				a := arrival{reached: i%8 < 4, group: i % 2}
				a.walk(tt.steps(i), math.MaxUint32, c.narrowed)
				c.arrivals = append(c.arrivals, a)
			}
			var did, others, people float64
			for _, cell := range c.compare(0, tt.as).of {
				did, others, people = did+cell.did.n(), others+cell.others.n(), people+cell.people.n()
			}
			if did != tt.did || others != tt.others || people != tt.people {
				t.Errorf("%.0f did it beside %.0f chances of %.0f others, want %.0f beside %.0f of %.0f", did, others, people, tt.did, tt.others, tt.people)
			}
		})
	}
}

// A push comes by itself. Some send it as something that people do, so most of an idea's events decide.
func TestComesByItself(t *testing.T) {
	push, tap := []step{page(0), click(minute, 0).passive()}, []step{page(0), click(minute, 0)}
	for _, tt := range []struct {
		pushes, taps int
		want         bool
	}{{0, 10, false}, {10, 0, true}, {6, 4, true}, {4, 6, false}, {0, 0, false}} {
		c := crowd{rates: everybody(1)}.with(tt.pushes, 50, "iOS", push...).with(tt.taps, 50, "iOS", tap...).with(20, 50, "iOS", page(0))
		if got := c.comesByItself(0); got != tt.want {
			t.Errorf("%d pushes and %d taps come by themselves: %t, want %t", tt.pushes, tt.taps, got, tt.want)
		}
	}
	// Few of those who tapped it came back, and all of those are read, but only one in ten of the others.
	c := crowd{rates: everybody(1)}.with(40, 100, "iOS", push...).with(10, 0, "iOS", tap...)
	c.rates = rates{whoever: side{all, all / 10}, did: []side{{all, all / 10}}}
	for i := range c.arrivals {
		c.arrivals[i].draw = all/10 - 1
	}
	if c.comesByItself(0) {
		t.Error("40 pushes and 100 taps come by themselves, of which 10 are read")
	}
}

// It means nothing: every second one does it at each of these steps, if they haven't yet. But whoever takes more of them has
// more chances to, and comes back more often as well.
func TestMoreStepsAreMoreChances(t *testing.T) {
	alike := crowd{narrowed: []uint64{1}, rates: everybody(1)}
	for i, n := range []int{160, 80, 40, 20, 10} {
		alike = alike.with(n, 80, "iOS", taken(15, 10+i)...)
	}
	alike = alike.with(10, 80, "iOS", taken(15, 15)...).with(160, 20, "iOS", taken(11, 10)...).with(160, 20, "iOS", taken(11, 11)...)
	for _, as := range []activity{asActiveUntilThen, asManyOfItsKind} {
		if s := alike.compare(0, as).sides(1, nil); s.did != 470 || math.Abs(s.share-s.others) > 0.001 {
			t.Errorf("beside others as %d: %.0f did it, %.4f of them came back and %.4f of the others, want 470 and both about alike", as, s.did, s.share, s.others)
		}
	}
	// Over the day too, when few do it: 1 in 100 at each step.
	few := crowd{narrowed: []uint64{1}, rates: everybody(1)}.
		with(20, 20, "iOS", taken(2, 1)...).with(980, 20, "iOS", taken(2, 2)...).
		with(80, 60, "iOS", taken(8, 7)...).with(920, 60, "iOS", taken(8, 8)...)
	for _, as := range []activity{asActiveAllDay, itsKindAllDay} {
		if s := few.compare(0, as).sides(1, nil); s.did != 100 || math.Abs(s.times()-1) > 0.01 {
			t.Errorf("beside others as %d: %.0f did it, %.4f of them came back and %.4f of the others, want 100 and both about alike", as, s.did, s.share, s.others)
		}
	}
}

func TestKeenPeopleLookGoodOnlyAtFirstSight(t *testing.T) {
	c := keenOnes()
	atFirstSight := c.compare(0, howeverActive).sides(width(1), nil).times()
	if atFirstSight < 1.3 {
		t.Errorf("at first sight they come back %.2f times as often, want at least 1.3: these people prove nothing", atFirstSight)
	}
	for name, as := range map[string]activity{"as active until then": asActiveUntilThen, "as active all day": asActiveAllDay} {
		if got := c.compare(0, as).sides(width(1), nil).times(); got < 0.93 || got > 1.07 {
			t.Errorf("against others %s they come back %.2f times as often, want about as often", name, got)
		}
	}
}

func TestARealEffectShows(t *testing.T) {
	c := movedOnes()
	for name, as := range map[string]activity{"as active until then": asActiveUntilThen, "as active all day": asActiveAllDay} {
		s := c.compare(0, as).sides(width(1), nil)
		if s.low <= 0 || s.times() < 1.2 || s.times() > 1.7 {
			t.Errorf("against others %s they come back %.2f times as often, by %.3f to %.3f, want clearly more often", name, s.times(), s.low, s.high)
		}
	}
}

// Nobody comes back because of these: things that people do by chance, and which lesson they took, beside others who took one. On
// average those who did it come back as often as the others. By chance they are as far apart as a range expects, so few pass.
func TestMadeUpIdeasRarelyPass(t *testing.T) {
	lessons := []mark{{often: 0.2, lift: 1.4}}
	for i := range mostIdeas - 1 {
		lessons = append(lessons, mark{often: []float64{0.05, 0.1, 0.3}[i%3], of: 1})
	}
	for _, tt := range []struct {
		name   string
		marks  []mark
		madeUp int // which of them is the first that means nothing
		q      asked
	}{
		{"actions", nothing(mostIdeas), 0, asked{}},
		{"lessons", lessons, 1, asked{ofItsKind: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tried, only, late int
			var times, apart float64
			for seed := range uint64(3) {
				c := made{n: 2_000, marks: tt.marks}.crowd(100 + seed)
				for i := tt.madeUp; i < mostIdeas; i++ {
					tried++
					views := []cells{c.compare(i, tt.q.then()), c.compare(i, tt.q.allDay())}
					if s := together(views, width(1), nil); s.ahead || s.behind {
						only++
					}
					if s := together(views, width(40), nil); s.ahead || s.behind {
						late++
					}
					s := views[0].sides(1, nil)
					times += s.times()
					by := 2 * (s.share - s.others) / (s.high - s.low) // standard errors
					apart += by * by
				}
			}
			times, apart = times/float64(tried), math.Sqrt(apart/float64(tried))
			t.Logf("of %d, %d pass as the only one and %d as the 40th, they come back %.3f times as often, and are %.2f standard errors apart", tried, only, late, times, apart)
			if only > 6 || late > 1 {
				t.Errorf("of %d made-up ones %d pass as the only one tried and %d as the 40th, want at most 6 and 1", tried, only, late)
			}
			if math.IsNaN(times) || math.Abs(times-1) > 0.04 {
				t.Errorf("whoever did one comes back %.3f times as often on average, want as often", times)
			}
			if math.IsNaN(apart) || math.Abs(apart-1) > 0.2 {
				t.Errorf("the two sides are %.2f standard errors apart on average, want 1", apart)
			}
		})
	}
}

func TestOnlyPeopleOfOneSystemAreCompared(t *testing.T) {
	// They come back more often on iOS, where alone people do it.
	c := made{n: 6_000, marks: []mark{{often: 0.05, only: "iOS"}}}.crowd(4)
	if got := c.compare(0, asActiveUntilThen).sides(width(1), nil).times(); got < 0.93 || got > 1.07 {
		t.Errorf("something that means nothing on iOS makes people come back %.2f times as often, want about as often", got)
	}
}

func TestASampleSaysTheSame(t *testing.T) {
	const samples = 10
	whole := made{n: 8_000, marks: []mark{{often: 0.02, lift: 1.4}, {often: 0.05}}}.crowd(5)
	for _, r := range []rates{
		{whoever: side{all, all / 5}, did: []side{{all, all / 2}, {all / 2, all / 2}}, ofKind: make([]side, 2)},
		{whoever: side{all / 2, all / 10}, did: []side{{all / 2, all / 4}, {all / 4, all}}, ofKind: make([]side, 2)},
	} {
		got := make([]sides, 2) // of each idea, on average
		for seed := range uint64(samples) {
			c := whole.sample(r, 1000+seed)
			for i := range got {
				s := c.compare(i, asActiveUntilThen).sides(width(1), nil)
				got[i].did, got[i].share, got[i].others = got[i].did+s.did/samples, got[i].share+s.share/samples, got[i].others+s.others/samples
			}
		}
		for i, s := range got {
			want := whole.compare(i, asActiveUntilThen).sides(width(1), nil)
			t.Logf("idea %d at %v: %.0f did it, %.4f against %.4f, and of everybody %.0f, %.4f against %.4f", i, r, s.did, s.share, s.others, want.did, want.share, want.others)
			// In a sample fewer of the most active have others like them, so both shares are a little lower.
			if math.Abs(s.share-want.share) > 0.03 || math.Abs(s.share-s.others-want.share+want.others) > 0.0075 {
				t.Errorf("idea %d at %v: %.3f against %.3f on average, want everybody's %.3f against %.3f", i, r, s.share, s.others, want.share, want.others)
			}
			if math.Abs(s.did/want.did-1) > 0.02 {
				t.Errorf("idea %d at %v: %.0f did it on average, want everybody's %.0f", i, r, s.did, want.did)
			}
		}
	}
}

func TestWhoDidAnotherIdeaIsNoExtraOther(t *testing.T) {
	c := made{n: 5_000, marks: []mark{{often: 0.02}, {often: 0.02, lift: 1.5}}}.crowd(6)
	tenth := side{all / 10, all / 10}
	thin := rates{whoever: tenth, did: []side{tenth, tenth}, ofKind: make([]side, 2)}
	want := c.sample(thin, 7).compare(0, asActiveUntilThen).sides(width(1), nil)
	thin.did = []side{tenth, {all, all}} // everybody who did the other one is read too
	got := c.sample(thin, 7).compare(0, asActiveUntilThen).sides(width(1), nil)
	if got != want {
		t.Errorf("reading more people for another idea changes this one from %+v to %+v", want, got)
	}
	// Those who did the other one are read to be counted, each as one.
	did, whole := c.sample(thin, 7).compare(1, asActiveUntilThen).sides(width(1), nil).did, c.compare(1, asActiveUntilThen).sides(width(1), nil).did
	if did != whole {
		t.Errorf("%v did the other one, want everybody's %v", did, whole)
	}
}

// When few of those are read who didn't reach the outcome, others who did say nothing about how many do.
func TestOthersOfOneKindAreNotEnough(t *testing.T) {
	c := crowd{groups: []group{{}}, rates: rates{whoever: side{all, all / 100}, did: []side{{all, all}}}}
	for i := range 40 {
		a := arrival{reached: i%4 > 0, draw: all / 2}
		a.walk([]step{click(0, i%2)}, math.MaxUint32, nil) // half do it, and half something else
		c.arrivals = append(c.arrivals, a)
	}
	if s := c.compare(0, asActiveUntilThen).sides(1, nil); s.did != 20 || s.alike != 0 {
		t.Errorf("%v of %v have others like them, want none of 20", s.alike, s.did)
	}
}

// A few others look as if another share of them had reached the outcome, where those who did are read more often than the rest, or
// each count for more.
func TestAFewOthers(t *testing.T) {
	const share, draws = 0.1, 4_000
	for _, tt := range []struct {
		name   string
		n      int
		read   side
		counts side // for how many each of a part counts
	}{
		{"those who reached it are read ten times as often", 150, side{all, all / 10}, side{1, 1}},
		{"those who reached it count for ten each", 50, side{all, all}, side{10, 1}},
	} {
		rnd := rand.New(rand.NewPCG(8, 0))
		c := cells{did: side{all, all}, others: tt.read}
		var others float64
		for range draws {
			one := cell{did: side{1, 1}, sure: enoughOthers}
			for range tt.n {
				if reached := rnd.Float64() < share; float64(rnd.IntN(all)) < c.others.of(reached) {
					n := tt.counts.of(reached)
					one.others, one.squares = one.others.plus(reached, n), one.squares.plus(reached, n*n)
				}
			}
			c.of = []cell{one}
			others += c.sides(1, nil).others / draws
		}
		whole := side{share, 1 - share}.by(tt.counts)
		if want := whole.reached / whole.n(); math.Abs(others/want-1) > 0.02 {
			t.Errorf("%s: %.4f of the others reached it on average, want %.4f", tt.name, others, want)
		}
	}
}

// Where some of the others count for more than others, the range is still as wide as chance makes it, whoever they are.
func TestTheRangeWhereSomeCountForMore(t *testing.T) {
	const draws = 4_000
	for _, tt := range []struct {
		name   string
		share  float64
		counts side // for how many each of a part counts, and up to four times as many
	}{
		{"whether they reached it or not", 0.3, side{1, 1}},
		{"the few who reached it count for more", 0.05, side{5, 1}},
		{"the few who reached it count for less", 0.05, side{1, 5}},
	} {
		rnd := rand.New(rand.NewPCG(9, 0))
		c := cells{did: side{all, all}, others: side{all, all / 2}}
		var sum, squares, says float64
		for range draws {
			one := cell{did: side{1e12, 1e12}, sure: enoughOthers} // so many leave nothing to chance
			for range 400 {
				reached := rnd.Float64() < tt.share
				if n := tt.counts.of(reached) * float64(1+rnd.IntN(4)); float64(rnd.IntN(all)) < c.others.of(reached) {
					one.others, one.squares = one.others.plus(reached, n), one.squares.plus(reached, n*n)
				}
			}
			c.of = []cell{one}
			s := c.sides(1, nil)
			sum, squares, says = sum+s.others/draws, squares+s.others*s.others/draws, says+(s.high-s.low)/2/draws
		}
		whole := side{tt.share, 1 - tt.share}.by(tt.counts)
		if want := whole.reached / whole.n(); math.Abs(sum/want-1) > 0.015 {
			t.Errorf("%s: %.4f of the others reached it on average, want %.4f", tt.name, sum, want)
		}
		if apart := math.Sqrt(squares - sum*sum); math.Abs(says/apart-1) > 0.05 {
			t.Errorf("%s: the range goes %.4f to either side, want %.4f, by which the others' share varies", tt.name, says, apart)
		}
	}
}

// Six others say as much when each of them counts for ten as when each counts for one.
func TestTheRangeWhereAllCountForMore(t *testing.T) {
	six := func(each float64) sides {
		others := side{1, 5}
		one := cell{did: side{3, 4}, others: others.by(side{each, each}), squares: others.by(side{each * each, each * each}), sure: 6}
		return cells{did: side{all, all}, others: side{all, all}, of: []cell{one}}.sides(1, nil)
	}
	if one, ten := six(1), six(10); math.Abs(one.low-ten.low) > 1e-9 || math.Abs(one.high-ten.high) > 1e-9 {
		t.Errorf("when each counts for ten, the range is from %.4f to %.4f, want %.4f to %.4f, as when each counts for one", ten.low, ten.high, one.low, one.high)
	}
}

// How long those who got something had been away is their average, and not that of those who are read of them. Here all of those who
// came back are read, 10 after 40 minutes each, and a tenth of the 100 others, after an hour. So it is 58 minutes.
func TestTheAverageWaitIsOfEverybody(t *testing.T) {
	got := func(ms uint32) []step { return []step{page(0), click(ms, 0).passive()} }
	c := crowd{rates: everybody(1)}.with(10, 100, "iOS", got(40*minute)...).with(10, 0, "iOS", got(60*minute)...).
		with(7, 0, "iOS", page(0), click(57*minute)).with(8, 0, "iOS", page(0), click(59*minute))
	c.rates = rates{whoever: side{all, all}, did: []side{{all, all}}}
	if cells := c.compare(0, asLongAway).of; len(cells) != 1 || cells[0].people.n() != 15 || cells[0].waited != 50*minute {
		t.Errorf("where everybody is read, the cells are %+v, want one of 15 others who had been away for 50 minutes on average", cells)
	}
	c.rates = rates{whoever: side{all, all / 10}, did: []side{{all, all / 10}}}
	if cells := c.compare(0, asLongAway).of; len(cells) != 1 || cells[0].people.n() != 8 {
		t.Errorf("the cells are %+v, want one of the 8 who were away for longer than 58 minutes", cells)
	}
}

func TestOnceEach(t *testing.T) {
	c := cells{of: []cell{{did: side{5, 6}, others: side{40, 30}, squares: side{900, 400}, people: side{3, 4}, sure: 7}}}
	if got, want := c.onceEach().of[0], (cell{did: side{5, 6}, others: side{3, 4}, squares: side{3, 4}, people: side{3, 4}, sure: 7}); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	if c.of[0].others != (side{40, 30}) {
		t.Errorf("the cells themselves have %+v others now", c.of[0].others)
	}
}

// Whoever only landed had no chance to do it, so beside them nothing shows over the whole day. But where each of the others
// counts once, they do too: anybody can do something as they leave.
func TestWhoOnlyLanded(t *testing.T) {
	c := crowd{rates: everybody(1)}.with(1_000, 10, "iOS", page(0)).with(40, 50, "iOS", page(0), click(second, 0)).
		with(enoughOthers-1, 50, "iOS", page(0), click(second))
	if s := c.compare(0, asActiveAllDay).sides(1, nil); s.did != 40 || s.alike != 0 {
		t.Errorf("%.0f of %.0f have others like them, want none of 40", s.alike, s.did)
	}
	c = c.with(40, 50, "iOS", page(0), click(second), click(2*second))
	day := c.compare(0, asActiveAllDay)
	if s := day.sides(1, nil); s.alike != 40 || math.Abs(s.others-0.5) > 1e-9 {
		t.Errorf("beside %.0f of them, %.4f of the others came back, want half beside 40", s.alike, s.others)
	}
	if s := day.onceEach().sides(1, nil); s.alike != 40 || math.Abs(s.others-122.0/1_044) > 1e-9 {
		t.Errorf("beside %.0f of them, %.4f of the others came back with each counted once, want 122 of 1,044 beside 40", s.alike, s.others)
	}
}

func TestSampling(t *testing.T) {
	tests := []struct {
		name          string
		came, did     side
		read, readDid side
	}{
		{"a small project", side{300, 2_000}, side{40, 100}, side{300, 2_000}, side{40, 100}},
		{"38,000 in all", side{30_000, 8_000}, side{100, 100}, side{30_000, 8_000}, side{100, 100}},
		{"few reached it", side{1_000, 1_000_000}, side{50, 900_000}, side{1_000, 37_550}, side{50, 1_927}},
		{"few didn't", side{1_000_000, 1_000}, side{900_000, 50}, side{37_550, 1_000}, side{1_927, 50}},
		{"many of both", side{500_000, 700_000}, side{400_000, 400_000}, side{19_275, 19_275}, side{1_927, 1_927}},
		{"nobody came", side{}, side{}, side{}, side{}},
	}
	for _, tt := range tests {
		got := sampling(counted{came: tt.came, did: []side{tt.did}, ofKind: []side{tt.came}}, []int{1}, []uint64{1})
		read := func(n, rate side) side {
			n = n.read(rate)
			return side{math.Round(n.reached), math.Round(n.not)}
		}
		if whoever, did := read(tt.came, got.whoever), read(tt.did, got.did[0]); whoever != tt.read || did != tt.readDid {
			t.Errorf("%s: %v are read whatever they did, and %v of who did it, want %v and %v", tt.name, whoever, did, tt.read, tt.readDid)
		}
		// As many would be read of those who did something of its kind.
		if got.ofKind[0] != got.whoever {
			t.Errorf("%s: the rate of its kind is %v, want %v", tt.name, got.ofKind[0], got.whoever)
		}
	}
	// The range of a 40th idea is much wider, so it takes more on both sides.
	came := side{1e9, 1e9}
	one := sampling(counted{came: came, did: []side{came}}, []int{1}, nil)
	later := sampling(counted{came: came, did: []side{came, came, came}, ofKind: []side{came, came}}, []int{1, 40, 1}, []uint64{1<<0 | 1<<1, 1 << 2})
	if later.did[1].reached < 2.5*one.did[0].reached || later.whoever.not < 2.5*one.whoever.not || later.did[0] != one.did[0] ||
		later.ofKind[0] != later.whoever || later.ofKind[1] != one.whoever {
		t.Errorf("the rates are %v with a 40th idea and %v with the first alone, want higher ones for the 40th and for the others", later, one)
	}
}

func TestWidth(t *testing.T) {
	for q, want := range map[asked]float64{{tries: 1}: 1.960, {tries: 2}: 2.241, {tries: 40}: 3.227, {tries: 1, again: true}: 2.744, {tries: 40, again: true}: 4.518} {
		if got := q.width(); math.Abs(got-want) > 0.0005 {
			t.Errorf("the width of %+v is %.4f, want %.3f", q, got, want)
		}
	}
}

// However many ideas are read together, their people have to fit into memory. One alone always has enough of them.
func TestSamplingIsLimited(t *testing.T) {
	const tries = 200
	came := side{1e9, 1e9}
	n := counted{came: came}
	var narrowed []uint64
	for i := range mostIdeas {
		n.did, n.ofKind, narrowed = append(n.did, came), append(n.ofKind, came), append(narrowed, 1<<i)
	}
	together := sampling(n, slices.Repeat([]int{tries}, mostIdeas), narrowed)
	if got, room := together.reads(n), together.most(n); room > mostRead || got < 0.9*mostRead {
		t.Errorf("%.0f people are read for %d ideas, with room for %d, want nearly %d", got, mostIdeas, room, mostRead)
	}
	one := counted{came: came, did: n.did[:1], ofKind: n.ofKind[:1]}
	alone := sampling(one, []int{tries}, narrowed[:1])
	if want := all * mostWhoDid(tries) / came.not; alone.did[0].not != want {
		t.Errorf("alone, an idea's rate is %v, want %v", alone.did[0].not, want)
	}
	less := together.whoever.not / alone.whoever.not
	if a, b := together.did[3].reached/alone.did[0].reached, together.ofKind[3].not/alone.ofKind[0].not; math.Abs(a-less) > 1e-9 || math.Abs(b-less) > 1e-9 {
		t.Errorf("the rates are lowered to %.3f, %.3f and %.3f, want all alike", less, a, b)
	}
	// Nobody is left out where everybody fits.
	few := counted{came: side{40_000, 200_000}, did: slices.Repeat([]side{{100, 100}}, mostIdeas), ofKind: slices.Repeat([]side{{40_000, 200_000}}, mostIdeas)}
	if got, want := sampling(few, slices.Repeat([]int{tries}, mostIdeas), narrowed).did[0].not, all*mostWhoDid(tries)/100; got != want {
		t.Errorf("an idea's rate is %v where everybody fits, want %v", got, want)
	}
}

// mostRead people have to fit into a small server's memory.
func TestPeopleTakeLittleMemory(t *testing.T) {
	m := made{n: 4_000, marks: nothing(mostIdeas)}
	for i := range mostIdeas / 2 {
		m.marks[mostIdeas/2+i].of = 1 + i
	}
	heap := func() float64 {
		runtime.GC()
		var s runtime.MemStats
		runtime.ReadMemStats(&s)
		return float64(s.HeapAlloc)
	}
	before := heap()
	c := m.crowd(12)
	each := (heap() - before) / float64(len(c.arrivals))
	runtime.KeepAlive(c)
	t.Logf("%.0f bytes each", each)
	if each*mostRead > 100e6 {
		t.Errorf("%d people take %.0f MB, want at most 100", mostRead, each*mostRead/1e6)
	}
}

func TestReads(t *testing.T) {
	n := counted{came: side{1_000, 9_000}, did: []side{{100, 100}}, ofKind: []side{{500, 500}}}
	for _, tt := range []struct {
		r    rates
		want float64
	}{
		{rates{whoever: side{all / 10, all / 100}, did: []side{{all, 2 * all}}, ofKind: []side{{all / 2, all / 5}}}, 100 + 90 + 100 + 100 + 250 + 100},
		{rates{whoever: side{all, all}, did: []side{{all, all}}, ofKind: []side{{all, all}}}, 10_000}, // each once
	} {
		if got := tt.r.reads(n); got != tt.want {
			t.Errorf("at %v %.0f are read, want %.0f", tt.r, got, tt.want)
		}
	}
}
