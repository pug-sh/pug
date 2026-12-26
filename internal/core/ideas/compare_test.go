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

// Every second one is in another group.
func TestSides(t *testing.T) {
	const n = 40
	tests := []struct {
		name  string
		as    activity
		steps func(i int) []step
		// how many counted on each side
		did, others float64
	}{
		{"nobody stands on both sides of a state", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2},
		{"who does it later is one of the others until then", asActiveUntilThen, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0), click(second, 0)}
		}, n, n / 2},
		{"who landed on it is on neither side", asActiveUntilThen, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{page(0, 0), page(second, 0)}
			case 2, 3:
				return []step{page(0), click(second, 0)}
			}
			return []step{page(0), click(second)}
		}, n / 4, n / 2},
		{"over the day, only who never did it", asActiveAllDay, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0), click(second, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2},
		{"doing it makes nobody's day longer", asActiveAllDay, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0), click(11*minute, 0)}
			}
			return []step{click(0)}
		}, n / 2, n / 2},
		{"only within a group", asActiveUntilThen, func(i int) []step {
			if i%4 == 0 {
				return []step{click(0, 0)}
			}
			return []step{click(0)}
		}, n / 4, n / 4},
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
		}, n / 4, n / 4},
		{"who does it later is beside it until then", asManyOfItsKind, func(i int) []step {
			if i%4 < 2 {
				return []step{click(0, 0)}
			}
			return []step{click(0).ofKind(), click(second, 0).ofKind()}
		}, n, n / 2},
		{"nobody is beside themselves, also where two numbers are alike", asManyOfItsKind, func(i int) []step {
			var steps []step
			for j := range uint32(12) {
				steps = append(steps, click(j*second).ofKind())
			}
			if i%4 < 2 {
				steps[11] = click(11*second, 0).ofKind()
			}
			return steps
		}, n / 2, n / 2},
		{"over the day, only who did something else of its kind", itsKindAllDay, func(i int) []step {
			switch i % 8 {
			case 0, 1:
				return []step{click(0).ofKind(), click(second, 0).ofKind()}
			case 2, 3:
				return []step{click(0).ofKind()}
			}
			return []step{click(0)}
		}, n / 4, n / 4},
		{"at first sight, everybody of every group", howeverActive, func(i int) []step {
			if i%4 == 0 {
				return []step{click(0), click(second), click(11*minute, 0)}
			}
			return []step{click(0)}
		}, n / 4, 3 * n / 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := crowd{groups: []group{{month: "2026-03"}, {month: "2026-04"}}, narrowed: []uint64{1}, rates: everybody(1)}
			for i := range n {
				a := arrival{reached: i%8 < 4, group: i % 2}
				a.walk(tt.steps(i), math.MaxUint32, c.narrowed)
				c.arrivals = append(c.arrivals, a)
			}
			var did, others float64
			for _, cell := range c.compare(0, tt.as).of {
				did, others = did+cell.did.n(), others+cell.others.n()
			}
			if did != tt.did || others != tt.others {
				t.Errorf("%.0f who did it beside %.0f others, want %.0f beside %.0f", did, others, tt.did, tt.others)
			}
		})
	}
}

func TestKeenPeopleLookGoodOnlyAtFirstSight(t *testing.T) {
	c := keenOnes()
	atFirstSight := c.compare(0, howeverActive).sides(width(1), nil).times()
	if atFirstSight < 1.3 {
		t.Errorf("at first sight they come back %.2f times as often, want at least 1.3: these people prove nothing", atFirstSight)
	}
	if got := c.compare(0, asActiveUntilThen).sides(width(1), nil).times(); got < 0.93 || got > 1.07 {
		t.Errorf("against others as active until then they come back %.2f times as often, want about as often", got)
	}
	// How long somebody stayed says less than each step does, so most of the difference goes, and not all of it.
	if got := c.compare(0, asActiveAllDay).sides(width(1), nil).times(); got-1 > (atFirstSight-1)/2 {
		t.Errorf("against others as active all day they come back %.2f times as often, want under half of the lead at first sight, %.2f", got, atFirstSight)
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

// Where those who reached the outcome are read ten times as often as the rest, a few of both look as if more had reached it.
func TestAFewReadAtTwoRates(t *testing.T) {
	const share, draws = 0.1, 4_000
	rnd := rand.New(rand.NewPCG(8, 0))
	c := cells{did: side{all, all}, others: side{all, all / 10}}
	var others float64
	for range draws {
		one := cell{did: side{1, 1}, sure: enoughOthers}
		for range 150 {
			if reached := rnd.Float64() < share; float64(rnd.IntN(all)) < c.others.of(reached) {
				one.others = one.others.with(reached)
			}
		}
		c.of = []cell{one}
		others += c.sides(1, nil).others / draws
	}
	if math.Abs(others/share-1) > 0.02 {
		t.Errorf("%.4f of the others reached it on average, want %.4f", others, share)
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
