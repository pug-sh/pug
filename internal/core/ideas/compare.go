package ideas

import (
	"math"
	"math/bits"
	"slices"
	"time"
)

// all is the rate at which nobody is left out. A higher one has room: as many times more people would all be read too.
const all = 1_000_000

const (
	// enoughOthers is how many others a cell needs, or nobody in it counts. With fewer, a share is chance.
	enoughOthers = 5
	// forEach is how many others are read for each of those who did an idea, at most. Only those who had been as active
	// count, and those are few when it is something that people do late in their day.
	forEach = 10
	// mostRead is how many people are read together, however many ideas they are for. They take about 100 MB.
	mostRead = 300_000
)

// crowd is who a test looks at, in the order they came.
type crowd struct {
	arrivals []arrival
	groups   []group
	narrowed []uint64 // as walk takes it
	rates    rates
}

// side is a number for those who reached the outcome, and one for those who didn't.
type side struct{ reached, not float64 }

func (s side) n() float64 { return s.reached + s.not }

func (s side) of(reached bool) float64 {
	if reached {
		return s.reached
	}
	return s.not
}

// with is a side with one more on it.
func (s side) with(reached bool) side { return s.plus(reached, 1) }

// plus is a side with so many more on it.
func (s side) plus(reached bool, n float64) side {
	if reached {
		s.reached += n
	} else {
		s.not += n
	}
	return s
}

func (s side) by(t side) side { return side{s.reached * t.reached, s.not * t.not} }

func (s side) atLeast(t side) side { return side{max(s.reached, t.reached), max(s.not, t.not)} }

// read is how many are read of a side at these rates.
func (s side) read(rate side) side {
	return side{s.reached * min(all, rate.reached) / all, s.not * min(all, rate.not) / all}
}

// whole is how many there are of a side that was read at these rates.
func (s side) whole(rate side) side {
	return side{s.reached * all / min(all, rate.reached), s.not * all / min(all, rate.not)}
}

// each is for how many one of each part of a side counts, going by squares, the side with each one's number squared. Whoever
// counts for many says less than as many people would, and those who reach an outcome can count for more than the rest. A part
// with nobody on it goes by the other one.
func (s side) each(squares side) side {
	if s.reached == 0 || s.not == 0 {
		one := squares.n() / s.n()
		return side{one, one}
	}
	return side{squares.reached / s.reached, squares.not / s.not}
}

// share is how many of a side that was read at these rates reached the outcome, from 0 to 1, and the variance of that. each is
// for how many one of each part counts. The variance takes half a person more on either part, or a cell in which everybody did
// would count as certain.
func (s side) share(each, rate side) (share, variance float64) {
	of := func(s side) float64 {
		s = s.whole(rate)
		return s.reached / s.n()
	}
	p := of(side{s.reached + each.reached/2, s.not + each.not/2})
	people := side{s.reached / each.reached, s.not / each.not}
	return of(s), p * p * (1 - p) * (1 - p) * (1/(people.reached+0.5) + 1/(people.not+0.5)) * (people.n() + 1) / people.n()
}

// counted is how many came in a window, also when only some of them are read.
type counted struct {
	came       side
	onSite     side   // who of them had a page view
	did        []side // by idea
	ofKind     []side // by kind, who did anything of it
	first      time.Time
	cookieless int64 // visitors without cookies, once a day. When the outcome is coming back, they aren't among who came
}

// rates say how many in a million are read: of all, whatever they did, of those who did each idea, and of those who did
// anything of each kind. Few do some things and few reach some outcomes, and in a sample at one rate hardly any of them would
// be left.
type rates struct {
	whoever     side
	did, ofKind []side
}

// sampling is the rates for so many people. tries is what each idea has, and narrowed is as walk takes it. Whoever is read
// whatever they did is one of the others for every idea, so the latest one says how many it takes: half of them reached the
// outcome, when as many did. The same goes for those of a kind and its ideas.
func sampling(n counted, tries []int, narrowed []uint64) rates {
	others := func(of side, tries int) side {
		half := forEach * mostWhoDid(tries)
		rate := func(part, rest float64) float64 {
			part = max(1, part)
			return all * max(half/part, min(1, (2*half-rest)/part))
		}
		return side{rate(of.reached, of.not), rate(of.not, of.reached)}
	}
	out := rates{whoever: others(n.came, slices.Max(tries))}
	for i, of := range tries {
		most := mostWhoDid(of)
		out.did = append(out.did, side{all * most / max(1, n.did[i].reached), all * most / max(1, n.did[i].not)})
	}
	for kind, ideas := range narrowed {
		latest := 1
		for i, of := range tries {
			if ideas>>i&1 == 1 {
				latest = max(latest, of)
			}
		}
		out.ofKind = append(out.ofKind, others(n.ofKind[kind], latest))
	}
	for out.most(n) > mostRead {
		out = out.times(0.95)
	}
	return out
}

// reads is about how many are read at these rates, or more, since somebody can be read for several reasons.
func (r rates) reads(n counted) float64 {
	read := n.came.read(r.whoever).n()
	for i, rate := range r.did {
		read += n.did[i].read(rate).n()
	}
	for kind, rate := range r.ofKind {
		read += n.ofKind[kind].read(rate).n()
	}
	return min(n.came.n(), read)
}

// most is how many people get room at these rates. Who is in a sample is chance, and a few can come between the count and
// the read, so there are more than reads says now and then, but hardly ever by six standard deviations.
func (r rates) most(n counted) int {
	expected := r.reads(n)
	return int(math.Ceil(expected + 6*math.Sqrt(expected)))
}

func (r rates) times(by float64) rates {
	factor := side{by, by}
	out := rates{whoever: r.whoever.by(factor)}
	for _, rate := range r.did {
		out.did = append(out.did, rate.by(factor))
	}
	for _, rate := range r.ofKind {
		out.ofKind = append(out.ofKind, rate.by(factor))
	}
	return out
}

// mostWhoDid is how many are read of those who did an idea and reached the outcome, and as many of those who did it and
// didn't. When both are rare, a range that is narrow enough for an answer takes a quarter as many of the rarer ones. The
// rest is for what the other parts leave to chance.
func mostWhoDid(tries int) float64 {
	z := wider * width(tries)
	return 4 * 4 * z * z / (wellAhead * wellAhead)
}

// activity says beside whom those who did something stand.
type activity int

const (
	// asActiveUntilThen is beside whoever took a step when they had been as active, and hadn't done it by then. Many of
	// them do it later. Without those, only the less keen ones would be left.
	asActiveUntilThen activity = iota
	// asActiveAllDay is beside who never did it and was as active over the whole day.
	asActiveAllDay
	// asLongAway is asActiveUntilThen for what comes while people are away, such as a push. They do nothing to get it, so it is
	// beside whoever had been as active and then took no step for as long, and hadn't got it by then. Each of them counts once.
	asLongAway
	// onceAllDay is asActiveAllDay for that: each of the others counts once.
	onceAllDay
	// asManyOfItsKind is beside whoever did something else of its kind, such as open another page, when they had done as many
	// such things, and hadn't done it by then. Whoever presses anything is keener than whoever reads, so beside any other
	// step every button would look good.
	asManyOfItsKind
	// itsKindAllDay is as asActiveAllDay, beside who did something else of its kind.
	itsKindAllDay
	// howeverActive is beside everybody who never did it, whenever and wherever they came from: what one sees at first
	// sight. All of it is in the first group.
	howeverActive
)

func (a activity) ofItsKind() bool { return a == asManyOfItsKind || a == itsKindAllDay }

// didAt is the rates at which those who did an idea are read.
func (c crowd) didAt(idea int) side { return c.rates.whoever.atLeast(c.rates.did[idea]) }

// othersAt is the rates at which those are read whom an idea is compared with.
func (c crowd) othersAt(idea int, as activity) side {
	out := c.rates.whoever
	for kind, ideas := range c.narrowed {
		if as.ofItsKind() && ideas>>idea&1 == 1 {
			out = out.atLeast(c.rates.ofKind[kind])
		}
	}
	return out
}

// leavesOthers says whether an idea's event leaves others who do something else of its kind: at least a tenth as many as do
// it. It has to have filters for that, and some that leave something out.
func (c crowd) leavesOthers(idea int) bool {
	var did, others side
	didAt, othersAt := c.didAt(idea), c.othersAt(idea, asManyOfItsKind)
	for _, a := range c.arrivals {
		if _, ok := a.deed(idea); ok && a.draw < didAt.of(a.reached) {
			did = did.with(a.reached)
		}
		if a.beside(idea) > 0 && a.draw < othersAt.of(a.reached) {
			others = others.with(a.reached)
		}
	}
	return others.n() > 0 && others.whole(othersAt).n() >= did.whole(didAt).n()/10
}

// comesByItself says whether an idea's event comes while people are away, as a push does. Most of those who got it decide, since
// an app can send the same event as something that people do.
func (c crowd) comesByItself(idea int) bool {
	var did, came side
	at := c.didAt(idea)
	for _, a := range c.arrivals {
		if d, ok := a.deed(idea); ok && a.draw < at.of(a.reached) {
			did = did.with(a.reached)
			if d.came {
				came = came.with(a.reached)
			}
		}
	}
	return came.whole(at).n() > did.whole(at).n()/2
}

// cells count one idea's two sides, by group and by how active people were. Those in which nobody did it are left out, so
// there are never more than people who did it, whatever systems and sources they made up.
type cells struct {
	of          []cell
	did, others side // the rates at which each side is read
}

type cell struct {
	group       int
	did, others side // each of the others counts once for every chance they had to do it
	squares     side // the same with each one's number of chances squared
	people      side // and with each of them counted once
	sure        int  // how many others who had a chance the lower of their two rates reads
	// waited is how long those who got it had taken no step, on average, in ms. Only asLongAway has it.
	waited float64
}

func (c crowd) compare(idea int, as activity) cells {
	out := cells{did: c.didAt(idea), others: c.othersAt(idea, as)}
	type place struct {
		group  int
		at     state
		waited uint8 // as longClass has it, for asLongAway
	}
	in := func(a arrival, at state, waited uint8) place {
		if as == howeverActive {
			return place{}
		}
		return place{a.group, at, waited}
	}
	cellAt := map[place]int{}
	for _, a := range c.arrivals {
		d, did := a.deed(idea)
		if !did || a.draw >= out.did.of(a.reached) {
			continue
		}
		at, waited := a.path[d.at].at, uint32(0)
		switch as {
		case asActiveUntilThen, howeverActive:
		case asLongAway:
			waited = d.waited
		case asManyOfItsKind:
			at = stepClass(a.beside(idea))
		case asActiveAllDay, onceAllDay, itsKindAllDay:
			at = stretchClass(int(d.rest))
		}
		p := in(a, at, longClass(waited))
		i, known := cellAt[p]
		if !known {
			i = len(out.of)
			cellAt[p] = i
			out.of = append(out.of, cell{group: p.group})
		}
		out.of[i].did = out.of[i].did.with(a.reached)
		out.of[i].waited += side{}.plus(a.reached, float64(waited)).whole(out.did).n()
	}
	for i := range out.of {
		out.of[i].waited /= out.of[i].did.whole(out.did).n()
	}
	for _, a := range c.arrivals {
		if a.landed>>idea&1 == 1 {
			continue // no side is theirs: they were on the page before they could open it
		}
		if a.draw >= out.others.of(a.reached) {
			continue
		}
		a.other(idea, as, func(at state, waited uint32, chances int) {
			for class := range longClass(waited) + 1 {
				i, known := cellAt[in(a, at, class)]
				if !known || float64(waited) < out.of[i].waited {
					continue
				}
				n := float64(chances)
				out.of[i].others = out.of[i].others.plus(a.reached, n)
				out.of[i].squares = out.of[i].squares.plus(a.reached, n*n)
				out.of[i].people = out.of[i].people.with(a.reached)
				if chances > 0 && a.draw < min(out.others.reached, out.others.not) {
					out.of[i].sure++
				}
			}
		})
	}
	return out
}

// longClass says how long somebody took no step, in classes that are each twice as wide as the one before. The first is under
// a second.
func longClass(ms uint32) uint8 { return uint8(bits.Len32(ms / 1000)) }

// other calls in with each state in which somebody was one of the others for an idea, with how long they waited there, for
// asLongAway, and with how many chances they had there to do it. Each step is one. Whoever takes more steps has more of them, and
// keen people take more, so if each of the others counted once, those who did it would be keener than the others, just because
// they had more chances. Over the whole day, whoever only landed is one of the others without any: they count only where each
// counts once.
func (a *arrival) other(idea int, as activity, in func(at state, waited uint32, chances int)) {
	d, did := a.deed(idea)
	ofItsKind := a.beside(idea)
	before := a.path
	if did {
		before = a.path[:d.at]
	}
	switch {
	case as == asActiveUntilThen:
		for _, s := range before {
			if s.chances > 0 {
				in(s.at, 0, int(s.chances))
			}
		}
		if did && d.before > 0 {
			in(a.path[d.at].at, 0, int(d.before))
		}
	case as == asLongAway:
		for _, s := range before {
			in(s.at, s.waited, 1)
		}
		// It could have come after every shorter wait.
		if did && longClass(d.waited) > 0 {
			in(a.path[d.at].at, 1000<<(longClass(d.waited)-1)-1, 1)
		}
	case as == asManyOfItsKind:
		for class, from := 0, 0; from < ofItsKind; class++ {
			until := ofItsKind
			if class < len(stepBounds) {
				until = min(until, stepBounds[class])
			}
			in(state(class), 0, until-from)
			from = until
		}
	case did:
	case as == asActiveAllDay:
		in(stretchClass(a.day), 0, a.chances())
	case as == onceAllDay:
		in(stretchClass(a.day), 0, 1)
	case as == itsKindAllDay && ofItsKind > 0:
		in(stretchClass(a.day), 0, ofItsKind)
	case as == howeverActive:
		in(0, 0, 1)
	}
}

// onceEach is the same cells with each of the others counted once, however many chances they had, or none.
func (c cells) onceEach() cells {
	c.of = slices.Clone(c.of)
	for i := range c.of {
		c.of[i].others, c.of[i].squares = c.of[i].people, c.of[i].people
	}
	return c
}

// sides is what a comparison says of those who did something and of the others.
type sides struct {
	did, rest     float64 // how many did it, and how many others there are beside them
	alike         float64 // how many of them have others like them. Only those count in the shares
	share, others float64 // of each side, how many reached the outcome, from 0 to 1
	low, high     float64 // the range of the difference
}

// sides puts the cells of the groups that in picks together, of all of them when it is nil. Each cell weighs as much as
// it holds of those who did it. z is how many standard errors the range goes to either side.
func (c cells) sides(z float64, in func(group int) bool) sides {
	var s sides
	var variance float64
	for _, cell := range c.of {
		if in != nil && !in(cell.group) {
			continue
		}
		did := cell.did.whole(c.did).n()
		s.did += did
		s.rest += cell.people.whole(c.others).n()
		if cell.sure < enoughOthers {
			continue
		}
		s.alike += did
		share, spread := cell.did.share(side{1, 1}, c.did)
		s.share += did * share
		variance += did * did * spread
		each := cell.others.each(cell.squares)
		share, spread = cell.others.share(each, c.others)
		// Where there are few, too many come out on the part that is read more often, or counts for less. One more who is like
		// them takes that out.
		share, _ = side{cell.others.reached + share*each.reached, cell.others.not + (1-share)*each.not}.share(each, c.others)
		s.others += did * share
		variance += did * did * spread
	}
	if s.alike == 0 {
		return s
	}
	s.share /= s.alike
	s.others /= s.alike
	half := z * math.Sqrt(variance) / s.alike
	s.low, s.high = s.share-s.others-half, s.share-s.others+half
	return s
}

// grown is what the cells would hold had so many times as many people come: as many times more of each part, up to what
// is read of it.
func (c cells) grown(times float64) cells {
	more := func(rate side) side {
		of := func(rate float64) float64 { return min(times*all, rate) / min(all, rate) }
		return side{of(rate.reached), of(rate.not)}
	}
	did, others, room := more(c.did), more(c.others), side{1 / times, 1 / times}
	out := cells{of: make([]cell, len(c.of)), did: c.did.by(room), others: c.others.by(room)}
	for i, cell := range c.of {
		cell.did = cell.did.by(did)
		cell.others, cell.squares, cell.people = cell.others.by(others), cell.squares.by(others), cell.people.by(others)
		out.of[i] = cell
	}
	return out
}

// width is how many standard errors a range goes to either side. With one try, luck puts 5 in 100 ranges beside the
// truth. The tries share those 5, or whoever tries 40 ideas finds one that holds up by luck.
func width(tries int) float64 { return math.Sqrt2 * math.Erfinv(1-0.05/float64(tries)) }

// wider is how many times as wide the range is in every test after an idea's first one, and in every search. They are
// about mostly the same people, night after night, and each gives luck another chance.
const wider = 1.4
