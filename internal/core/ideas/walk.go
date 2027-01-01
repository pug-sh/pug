package ideas

import (
	"math/bits"
	"slices"
	"time"
)

// group is what people have in common from the start. Only those of one group are compared.
type group struct {
	month   string // in which they came by the project's clock, such as 2006-01
	system  string // their $os, "" when nobody knows it
	source  string // on a website, the $channel of their first page
	visitor visitor
}

// visitor is whether somebody had come before.
type visitor uint8

const (
	cameBefore visitor = iota
	firstTime
	// unknowable is whoever comes without cookies, who has another id every day.
	unknowable
)

// step is something somebody did on the day they came.
type step struct {
	ms      uint32 // since they came
	matches uint64 // bit i: it is what idea i says. kindBit+k: it is of kind k. opened: it is a page or a screen
}

const (
	// mostIdeas is how many ideas are read together.
	mostIdeas = 20
	allIdeas  = 1<<mostIdeas - 1
	kindBit   = mostIdeas
	opened    = 1 << 63
)

// arrival is somebody's first day, or a visit, as far as a comparison needs it.
type arrival struct {
	at      time.Time // by the project's clock
	draw    float64   // under all: their place in a sample
	group   int       // among the crowd's
	reached bool
	who     uint32  // a hash of the person, the same on each of their days
	path    []phase // the states in which they had a chance to do something, in order
	deeds   []deed
	besides []uint16 // by idea, how many other things of its kind they did, until they did it
	landed  uint64   // bit i: the page they landed on is what idea i says
	day     int      // how many stretches they were active in
}

// phase is how many chances somebody had in a state. Each step they took there is one, except for landing: nobody does
// anything by that.
type phase struct {
	at      state
	chances uint16
}

// deed is an idea that somebody did.
type deed struct {
	idea   uint8
	at     uint8  // where in the path they did it first
	before uint16 // how many chances they had had there by then
	rest   uint8  // how many of the day's stretches hold anything else
}

// state says how active somebody had been when they took a step: how many steps before it, and in how many
// 10-minute stretches with it. The more there are, the less one more tells, so the classes get wider.
type state uint8

func stateOf(steps, stretches int) state { return 6*stepClass(steps) + stretchClass(stretches) }

var (
	stepBounds    = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 15, 20, 30, 50, 100}
	stretchBounds = []int{1, 2, 3, 5, 8}
)

func stepClass(steps int) state { return class(steps, stepBounds) }

func stretchClass(stretches int) state { return class(stretches, stretchBounds) }

// class is how many of the bounds n has reached.
func class(n int, bounds []int) state {
	c := 0
	for c < len(bounds) && n >= bounds[c] {
		c++
	}
	return state(c)
}

// walk follows the steps somebody took before until, which is when they reached an outcome of the same day. The steps are
// in the order they took them. narrowed has the ideas that are only some events of their kind, as bits, by kind.
func (a *arrival) walk(steps []step, until uint32, narrowed []uint64) {
	const stretch = 10 * 60 * 1000
	some := anyOf(narrowed)
	var landed bool
	var done uint64       // what they did, or landed on
	var onlyThat []uint64 // by stretch, the ideas that say all there is in it
	last := uint32(0)
	for taken, s := range steps {
		if s.ms >= until {
			break
		}
		ideas := s.matches & allIdeas
		lands := s.matches&opened != 0 && !landed
		if lands {
			landed = true
			// Everybody lands on some page, so an idea about any page is about the next one.
			a.landed = ideas & some
			done |= a.landed
			ideas = 0
		}
		if n := s.ms / stretch; len(onlyThat) == 0 || n != last {
			last = n
			onlyThat = append(onlyThat, ideas)
		} else {
			onlyThat[len(onlyThat)-1] &= ideas
		}
		if lands {
			continue
		}
		if at := stateOf(taken, len(onlyThat)); len(a.path) == 0 || at != a.path[len(a.path)-1].at {
			a.path = append(a.path, phase{at: at})
		}
		here := &a.path[len(a.path)-1]
		here.chances++
		for first := ideas &^ done; first != 0; first &= first - 1 {
			a.deeds = append(a.deeds, deed{idea: uint8(bits.TrailingZeros64(first)), at: uint8(len(a.path) - 1), before: here.chances - 1})
		}
		done |= ideas
		for kind, ideas := range narrowed {
			if s.matches>>(kindBit+kind)&1 == 0 {
				continue
			}
			for ideas &^= done; ideas != 0; ideas &= ideas - 1 {
				i := bits.TrailingZeros64(ideas)
				if n := i + 1 - len(a.besides); n > 0 {
					a.besides = append(a.besides, make([]uint16, n)...)
				}
				a.besides[i]++
			}
		}
	}
	a.day = len(onlyThat)
	for i := range a.deeds {
		a.deeds[i].rest = uint8(a.day)
		for _, only := range onlyThat {
			if only>>a.deeds[i].idea&1 == 1 {
				a.deeds[i].rest--
			}
		}
	}
}

func anyOf(narrowed []uint64) uint64 {
	var out uint64
	for _, ideas := range narrowed {
		out |= ideas
	}
	return out
}

// chances is how many chances they had in all. Whoever only landed had none.
func (a *arrival) chances() int {
	n := 0
	for _, s := range a.path {
		n += int(s.chances)
	}
	return n
}

// beside is how many other things of an idea's kind they did, until they did it.
func (a *arrival) beside(idea int) int {
	if idea >= len(a.besides) {
		return 0
	}
	return int(a.besides[idea])
}

func (a *arrival) deed(idea int) (deed, bool) {
	i := slices.IndexFunc(a.deeds, func(d deed) bool { return int(d.idea) == idea })
	if i < 0 {
		return deed{}, false
	}
	return a.deeds[i], true
}
