package ideas

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

// made is made-up people, whose numbers are nobody's. The keener somebody is, the more they do on their
// first day and the more often they come back, so whatever they do looks like a reason to come back.
type made struct {
	n     int
	marks []mark
	// stays is how often somebody comes back who isn't keen at all. Unset, 1 in 10 do.
	stays float64
	// alike is for people who come back as often however keen they are.
	alike bool
	from  time.Time
	days  int
}

// mark is something they do: each step is it with this probability.
type mark struct {
	often float64
	// lift is how many times as often those who do it come back because of it. Unset, it means nothing.
	lift float64
	// only is the system on which people do it. Unset, they do it on every one.
	only string
	// last is for what people only do as the last thing that day.
	last bool
	// until is the part of the time after which its effect is then instead. Unset, it never changes.
	until, then float64
	// of is which mark it is one of, counted from 1: each time they do that one, it is this with its probability, and else
	// something else of its kind. Unset, it is one of none.
	of int
}

func (m made) crowd(seed uint64) crowd {
	rnd := rand.New(rand.NewPCG(seed, 1))
	if m.from.IsZero() {
		m.from = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	}
	if m.days == 0 {
		m.days = 90
	}
	if m.stays == 0 {
		m.stays = 0.1
	}
	if len(m.marks) > mostIdeas {
		panic("a step has no bits for so many ideas")
	}
	c := crowd{rates: everybody(len(m.marks))}
	for i, k := range m.marks {
		if k.of == 0 {
			continue
		}
		if none := k.of - len(c.narrowed); none > 0 {
			c.narrowed = append(c.narrowed, make([]uint64, none)...)
		}
		c.narrowed[k.of-1] |= 1 << i
	}
	of := map[group]int{}
	for i := range m.n {
		part := float64(i) / float64(m.n)
		at := m.from.Add(time.Duration(part * float64(m.days) * 24 * float64(time.Hour)))
		g := group{month: at.Format("2006-01"), system: "Android"}
		if rnd.IntN(3) == 0 {
			g.system = "iOS"
		}
		keen := rnd.ExpFloat64()
		back := m.stays
		if !m.alike {
			back += (0.6 - m.stays) * (1 - math.Exp(-keen/2))
		}
		if g.system == "iOS" {
			back *= 1.4
		}
		var steps []step
		var ms float64
		var did uint64
		length := min(300, 1+int(12*keen))
		for s := range length {
			next := step{ms: uint32(ms)}
			for j, k := range m.marks {
				if k.of > 0 && next.matches>>(k.of-1)&1 == 0 || k.last && s < length-1 {
					continue
				}
				if (k.only == "" || k.only == g.system) && rnd.Float64() < k.often {
					next.matches |= 1 << j
					if j < len(c.narrowed) {
						next.matches |= 1 << (kindBit + j)
					}
					lift := k.lift
					if k.until > 0 && part >= k.until {
						lift = k.then
					}
					if did>>j&1 == 0 && lift != 0 {
						back *= lift
					}
					did |= 1 << j
				}
			}
			steps = append(steps, next)
			gap := 40.0 // seconds, and now and then most of an hour
			if rnd.IntN(12) == 0 {
				gap = 3000
			}
			ms += 1000 * gap * rnd.ExpFloat64()
		}
		if _, ok := of[g]; !ok {
			of[g] = len(c.groups)
			c.groups = append(c.groups, g)
		}
		a := arrival{at: at, draw: float64(rnd.IntN(all)), group: of[g], reached: rnd.Float64() < back, who: uint32(i)}
		a.walk(steps, math.MaxUint32, c.narrowed)
		c.arrivals = append(c.arrivals, a)
	}
	return c
}

// Two crowds at which several tests look, since people take a while to make up. No test changes them.
var (
	// keenOnes did something that means nothing.
	keenOnes = sync.OnceValue(func() crowd { return made{n: 8_000, marks: []mark{{often: 0.03}}}.crowd(1) })
	// movedOnes did something that brings them back half as often again.
	movedOnes = sync.OnceValue(func() crowd { return made{n: 6_000, marks: []mark{{often: 0.03, lift: 1.5}}}.crowd(2) })
)

// with is the crowd and n people who all took these steps. So many in 100 of them reached the outcome. They come evenly over
// 30 days.
func (c crowd) with(n, reached int, system string, steps ...step) crowd {
	return c.until(math.MaxUint32, n, reached, system, steps...)
}

// until is with for people whose day is over then, such as when they order.
func (c crowd) until(end uint32, n, reached int, system string, steps ...step) crowd {
	c.arrivals, c.groups = slices.Clone(c.arrivals), slices.Clone(c.groups)
	in := slices.Index(c.groups, group{system: system})
	if in < 0 {
		in = len(c.groups)
		c.groups = append(c.groups, group{system: system})
	}
	for i := range n {
		a := arrival{at: today.AddDate(0, 0, -60).Add(30 * day / time.Duration(n) * time.Duration(i)), group: in, who: uint32(len(c.arrivals))}
		a.reached = (i+1)*reached/100 > i*reached/100
		a.walk(steps, end, c.narrowed)
		c.arrivals = append(c.arrivals, a)
	}
	slices.SortStableFunc(c.arrivals, func(a, b arrival) int { return a.at.Compare(b.at) })
	return c
}

// sample is what is left of a crowd at these rates, after a new draw.
func (c crowd) sample(r rates, seed uint64) crowd {
	rnd := rand.New(rand.NewPCG(seed, 2))
	out := crowd{groups: c.groups, narrowed: c.narrowed, rates: r}
	for _, a := range c.arrivals {
		a.draw = float64(rnd.IntN(all))
		read := a.draw < r.whoever.of(a.reached)
		for _, d := range a.deeds {
			read = read || a.draw < r.did[d.idea].of(a.reached)
		}
		for kind, ideas := range c.narrowed {
			read = read || a.didOneOf(ideas) && a.draw < r.ofKind[kind].of(a.reached)
		}
		if read {
			out.arrivals = append(out.arrivals, a)
		}
	}
	return out
}

// didOneOf says whether somebody did anything of a kind that these ideas narrow, besides landing on it.
func (a *arrival) didOneOf(ideas uint64) bool {
	for i := range mostIdeas {
		if _, did := a.deed(i); ideas>>i&1 == 1 && (did || a.beside(i) > 0) {
			return true
		}
	}
	return false
}

// counts are what pug counts of a crowd.
func (c crowd) counts() counted {
	n := counted{did: make([]side, len(c.rates.did)), ofKind: make([]side, len(c.narrowed))}
	for _, a := range c.arrivals {
		n.came = n.came.with(a.reached)
		for _, d := range a.deeds {
			n.did[d.idea] = n.did[d.idea].with(a.reached)
		}
		for kind, ideas := range c.narrowed {
			if a.didOneOf(ideas) {
				n.ofKind[kind] = n.ofKind[kind].with(a.reached)
			}
		}
	}
	return n
}

// read is what pug reads of a crowd when each idea is the nth tried.
func (c crowd) read(nth int, seed uint64) crowd {
	return c.sample(sampling(c.counts(), slices.Repeat([]int{nth}, len(c.rates.did)), c.narrowed), seed)
}

// everybody is the rates at which nobody is left out, and nobody would be of a million times as many.
func everybody(ideas int) rates {
	whole := side{all * all, all * all}
	r := rates{whoever: whole}
	for range ideas {
		r.did, r.ofKind = append(r.did, whole), append(r.ofKind, whole)
	}
	return r
}

// nothing is n marks that mean nothing, done rarely and often.
func nothing(n int) []mark {
	var out []mark
	for i := range n {
		out = append(out, mark{often: []float64{0.01, 0.03, 0.08}[i%3]})
	}
	return out
}
